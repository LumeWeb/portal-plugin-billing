package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal-plugin-billing/pkg/subscription"
	"go.lumeweb.com/portal/core"
	"go.uber.org/zap"
)

const (
	SubscriptionExpirationJobSourceID = "billing"
	SubscriptionExpirationJobType     = "plugin.billing.subscription_expiration"
	subscriptionExpirationBatchSize   = 100
)

// SubscriptionExpirationJob advances subscriptions whose billing period has
// ended. During the standard grace period the subscription stays active but is
// marked past due. After grace it is deactivated through the normal
// deactivation path, which also resets the user's quota plan.
type SubscriptionExpirationJob struct {
	*core.BaseCronJob
}

// NewSubscriptionExpirationJob creates a new subscription expiration job.
func NewSubscriptionExpirationJob() core.CronJob {
	job := &SubscriptionExpirationJob{}

	jobID := uuid.New()
	scheduleDef := core.NewCronScheduleDefinition(core.CronScheduleTypeHourly)

	job.BaseCronJob = core.NewBaseCronJob(
		jobID,
		core.JobOriginPlugin,
		SubscriptionExpirationJobSourceID,
		"Billing Subscription Expiration",
		scheduleDef,
		nil,
		core.WithExplicitJobType(SubscriptionExpirationJobType),
	)

	return job
}

// Run executes the subscription expiration job.
func (j *SubscriptionExpirationJob) Run(ctx core.Context, eventCtx context.Context) error {
	ctx.Logger().Info("Starting subscription expiration")

	billingSvc := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
	if billingSvc == nil {
		return fmt.Errorf("billing service not available")
	}

	now := time.Now().UTC()
	gracePeriod := subscription.GracePeriodDefault()
	renewed := 0
	pastDue := 0
	deactivated := 0
	errors := 0
	expiredCount := 0
	afterID := uint(0)

	for {
		subscribers, err := billingSvc.GetExpiredSubscriptions(ctx, now, afterID, subscriptionExpirationBatchSize)
		if err != nil {
			return fmt.Errorf("failed to get expired subscriptions: %w", err)
		}
		if len(subscribers) == 0 {
			break
		}
		expiredCount += len(subscribers)
		afterID = subscribers[len(subscribers)-1].ID

		for _, subscriber := range subscribers {
			if subscriber.BillingPeriodEnd == nil {
				continue
			}

			periodEnd := subscriber.BillingPeriodEnd
			renewal, renewErr := billingSvc.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
			if renewErr != nil {
				ctx.Logger().Error("Failed to renew expired subscription from balance",
					zap.Uint("subscriber_id", subscriber.ID),
					zap.Uint("user_id", subscriber.UserID),
					zap.String("gateway_type", subscriber.GatewayType),
					zap.Error(renewErr))
				errors++
				// Fall through to grace/deactivation using the stale period end
				// so a persistent renewal error cannot grant free access.
			} else if renewal != nil {
				switch renewal.Status {
				case pluginCore.SubscriptionRenewalStatusRenewed:
					renewed++
					continue
				case pluginCore.SubscriptionRenewalStatusNotDue:
					continue
				}
				if renewal.BillingPeriodEnd != nil {
					periodEnd = renewal.BillingPeriodEnd
				}
			}

			graceEnd := periodEnd.Add(gracePeriod)
			if now.Before(graceEnd) {
				if err := billingSvc.MarkSubscriberPastDue(ctx, subscriber.UserID, subscriber.GatewayType); err != nil {
					ctx.Logger().Error("Failed to mark expired subscription past due",
						zap.Uint("user_id", subscriber.UserID),
						zap.String("gateway_type", subscriber.GatewayType),
						zap.Time("billing_period_end", *periodEnd),
						zap.Time("grace_ends_at", graceEnd),
						zap.Error(err))
					errors++
					continue
				}
				pastDue++
				continue
			}

			deactivatedNow, err := billingSvc.DeactivateExpiredSubscriber(ctx, subscriber.ID, subscriber.GatewayType, now)
			if err != nil {
				ctx.Logger().Error("Failed to deactivate expired subscription",
					zap.Uint("user_id", subscriber.UserID),
					zap.String("gateway_type", subscriber.GatewayType),
					zap.Time("billing_period_end", *periodEnd),
					zap.Time("grace_ends_at", graceEnd),
					zap.Error(err))
				errors++
				continue
			}
			if deactivatedNow {
				deactivated++
			}
		}

		if len(subscribers) < subscriptionExpirationBatchSize {
			break
		}
	}

	ctx.Logger().Info("Subscription expiration completed",
		zap.Int("expired_count", expiredCount),
		zap.Int("renewed_count", renewed),
		zap.Int("past_due_count", pastDue),
		zap.Int("deactivated_count", deactivated),
		zap.Int("error_count", errors))

	return nil
}
