package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal/core"
	"go.uber.org/zap"
)

const (
	SubscriptionRenewalJobSourceID = "billing"
	SubscriptionRenewalJobType     = "plugin.billing.subscription_renewal"
	subscriptionRenewalBatchSize   = 100
)

// SubscriptionRenewalJob renews expired subscriptions whose owners have enough
// prepaid credit. Underfunded subscriptions are marked past due so the existing
// expiration job can apply grace and deactivation.
type SubscriptionRenewalJob struct {
	*core.BaseCronJob
}

// NewSubscriptionRenewalJob creates a new prepaid renewal job.
func NewSubscriptionRenewalJob() core.CronJob {
	job := &SubscriptionRenewalJob{}

	jobID := uuid.New()
	scheduleDef := core.NewCronScheduleDefinition(core.CronScheduleTypeHourly)

	job.BaseCronJob = core.NewBaseCronJob(
		jobID,
		core.JobOriginPlugin,
		SubscriptionRenewalJobSourceID,
		"Billing Subscription Renewal",
		scheduleDef,
		nil,
		core.WithExplicitJobType(SubscriptionRenewalJobType),
	)

	return job
}

// Run executes the prepaid subscription renewal job.
func (j *SubscriptionRenewalJob) Run(ctx core.Context, eventCtx context.Context) error {
	ctx.Logger().Info("Starting subscription renewal")

	billingSvc := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
	if billingSvc == nil {
		return fmt.Errorf("billing service not available")
	}

	now := time.Now().UTC()
	renewed := 0
	pastDue := 0
	skipped := 0
	errors := 0
	expiredCount := 0
	afterID := uint(0)

	for {
		subscribers, err := billingSvc.GetExpiredSubscriptions(ctx, now, afterID, subscriptionRenewalBatchSize)
		if err != nil {
			return fmt.Errorf("failed to get expired subscriptions: %w", err)
		}
		if len(subscribers) == 0 {
			break
		}
		expiredCount += len(subscribers)
		afterID = subscribers[len(subscribers)-1].ID

		for _, subscriber := range subscribers {
			result, err := billingSvc.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
			if err != nil {
				ctx.Logger().Error("Failed to renew subscription from balance",
					zap.Uint("subscriber_id", subscriber.ID),
					zap.Uint("user_id", subscriber.UserID),
					zap.String("gateway_type", subscriber.GatewayType),
					zap.Error(err))
				errors++
				if markErr := billingSvc.MarkSubscriberPastDue(ctx, subscriber.UserID, subscriber.GatewayType); markErr != nil {
					ctx.Logger().Error("Failed to mark subscription past due after renewal error",
						zap.Uint("user_id", subscriber.UserID),
						zap.String("gateway_type", subscriber.GatewayType),
						zap.Error(markErr))
					errors++
				} else {
					pastDue++
				}
				continue
			}

			switch result.Status {
			case pluginCore.SubscriptionRenewalStatusRenewed:
				renewed++
			case pluginCore.SubscriptionRenewalStatusInsufficientFunds:
				if err := billingSvc.MarkSubscriberPastDue(ctx, subscriber.UserID, subscriber.GatewayType); err != nil {
					ctx.Logger().Error("Failed to mark underfunded subscription past due",
						zap.Uint("user_id", subscriber.UserID),
						zap.String("gateway_type", subscriber.GatewayType),
						zap.Error(err))
					errors++
					continue
				}
				pastDue++
			default:
				skipped++
			}
		}

		if len(subscribers) < subscriptionRenewalBatchSize {
			break
		}
	}

	ctx.Logger().Info("Subscription renewal completed",
		zap.Int("expired_count", expiredCount),
		zap.Int("renewed_count", renewed),
		zap.Int("past_due_count", pastDue),
		zap.Int("skipped_count", skipped),
		zap.Int("error_count", errors))

	return nil
}
