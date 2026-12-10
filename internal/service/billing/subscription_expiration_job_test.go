package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal-plugin-billing/internal/db/models"
	"go.lumeweb.com/portal-plugin-billing/pkg/subscription"
	quotaCore "go.lumeweb.com/portal-plugin-quota/core"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
)

func createSubscriberWithBillingEnd(t *testing.T, ctx core.Context, userID uint, isActive bool, end *time.Time) *models.Subscriber {
	t.Helper()

	start := time.Now().UTC().Add(-30 * 24 * time.Hour)
	if end != nil {
		start = end.Add(-30 * 24 * time.Hour)
	}

	subscriber := &models.Subscriber{
		UserID:             userID,
		GatewayType:        "stripe",
		ExternalID:         fmt.Sprintf("cus_%d", userID),
		SubscriptionID:     fmt.Sprintf("sub_%d", userID),
		IsActive:           isActive,
		BillingPeriodStart: &start,
		BillingPeriodEnd:   end,
		PaymentStatus:      "succeeded",
	}

	require.NoError(t, ctx.DB().Create(subscriber).Error)
	return subscriber
}

func TestNewSubscriptionExpirationJob(t *testing.T) {
	job := NewSubscriptionExpirationJob()

	assert.NotNil(t, job)
	assert.NotEmpty(t, job.ID())
	assert.Equal(t, core.JobOriginPlugin, job.Origin())
	assert.Equal(t, SubscriptionExpirationJobSourceID, job.SourceID())
	assert.Equal(t, "Billing Subscription Expiration", job.DisplayName())
	assert.Equal(t, SubscriptionExpirationJobType, job.Type())
}

func TestSubscriptionExpirationJobConstants(t *testing.T) {
	assert.Equal(t, "billing", SubscriptionExpirationJobSourceID)
	assert.Equal(t, "plugin.billing.subscription_expiration", SubscriptionExpirationJobType)
}

func TestBillingService_GetExpiredSubscriptions(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		pastEnd := now.Add(-time.Hour)
		beyondGraceEnd := now.Add(-subscription.GracePeriodDefault() - time.Hour)
		futureEnd := now.Add(time.Hour)

		createSubscriberWithBillingEnd(t, ctx, 101, true, &pastEnd)
		createSubscriberWithBillingEnd(t, ctx, 102, true, &beyondGraceEnd)
		createSubscriberWithBillingEnd(t, ctx, 103, true, &futureEnd)
		createSubscriberWithBillingEnd(t, ctx, 104, true, nil)
		createSubscriberWithBillingEnd(t, ctx, 105, false, &pastEnd)
		pastDueWithinGrace := createSubscriberWithBillingEnd(t, ctx, 106, true, &pastEnd)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("id = ?", pastDueWithinGrace.ID).
			Update("payment_status", pluginCore.PaymentStatusPastDue).Error)

		subscribers, err := service.GetExpiredSubscriptions(ctx, now, 0, 100)
		require.NoError(tb, err)
		require.Len(tb, subscribers, 3)

		userIDs := []uint{subscribers[0].UserID, subscribers[1].UserID, subscribers[2].UserID}
		assert.ElementsMatch(tb, []uint{101, 102, 106}, userIDs)

		first, err := service.GetExpiredSubscriptions(ctx, now, 0, 1)
		require.NoError(tb, err)
		require.Len(tb, first, 1)

		second, err := service.GetExpiredSubscriptions(ctx, now, first[0].ID, 1)
		require.NoError(tb, err)
		require.Len(tb, second, 1)
		assert.NotEqual(tb, first[0].ID, second[0].ID)
	}, getBillingTestOptions())
}

func TestBillingService_MarkSubscriberPastDue(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		pastEnd := time.Now().UTC().Add(-time.Hour)
		subscriber := createSubscriberWithBillingEnd(t, ctx, 201, true, &pastEnd)

		err := service.MarkSubscriberPastDue(ctx, subscriber.UserID, subscriber.GatewayType)
		require.NoError(tb, err)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.PaymentStatusPastDue, stored.PaymentStatus)
		assert.True(tb, stored.IsActive)
	}, getBillingTestOptions())
}

func TestBillingService_EntitlementChecksRespectBillingPeriodEnd(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		withinGraceEnd := now.Add(-time.Hour)
		beyondGraceEnd := now.Add(-subscription.GracePeriodDefault() - time.Hour)

		createSubscriberWithBillingEnd(t, ctx, 301, true, nil)
		createSubscriberWithBillingEnd(t, ctx, 302, true, &withinGraceEnd)
		createSubscriberWithBillingEnd(t, ctx, 303, true, &beyondGraceEnd)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("user_id IN ?", []uint{301, 302}).
			Update("pricing_plan_period_id", 1).Error)

		for _, userID := range []uint{301, 302} {
			active, err := service.IsUserActiveSubscriber(ctx, userID)
			require.NoError(tb, err)
			assert.True(tb, active, "user %d should keep access through grace", userID)

			subscriber, err := service.GetActiveSubscription(ctx, userID)
			require.NoError(tb, err)
			assert.NotNil(tb, subscriber, "user %d should have an active subscription through grace", userID)

			subscriber, err = service.GetActiveSubscriber(ctx, userID, "stripe")
			require.NoError(tb, err)
			assert.NotNil(tb, subscriber, "user %d should have a gateway subscription through grace", userID)
		}

		active, err := service.IsUserActiveSubscriber(ctx, 303)
		require.NoError(tb, err)
		assert.False(tb, active, "user 303 should lose the entitlement after grace")

		subscriber, err := service.GetActiveSubscription(ctx, 303)
		require.NoError(tb, err)
		assert.Nil(tb, subscriber, "user 303 should not have an active subscription after grace")

		subscriber, err = service.GetActiveSubscriber(ctx, 303, "stripe")
		require.NoError(tb, err)
		assert.Nil(tb, subscriber, "user 303 should not have a gateway subscription after grace")
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_MarksPastDueWithinGrace(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		pastEnd := time.Now().UTC().Add(-time.Hour)
		subscriber := createSubscriberWithBillingEnd(t, ctx, 401, true, &pastEnd)

		err := NewSubscriptionExpirationJob().Run(ctx, context.Background())
		require.NoError(tb, err)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive)
		assert.Equal(tb, pluginCore.PaymentStatusPastDue, stored.PaymentStatus)
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_DeactivatesAfterGraceAndResetsQuota(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		expiredEnd := time.Now().UTC().Add(-subscription.GracePeriodDefault() - time.Hour)
		subscriber := createSubscriberWithBillingEnd(t, ctx, 402, true, &expiredEnd)
		willCancelAt := time.Now().UTC().Add(-30 * time.Minute)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("id = ?", subscriber.ID).
			Updates(map[string]any{
				"pricing_plan_period_id": 1,
				"will_cancel_at":         willCancelAt,
			}).Error)

		mockQuota.EXPECT().ResetUserQuotaPlan(mock.Anything, uint(402)).Return(nil).Once()

		err := NewSubscriptionExpirationJob().Run(ctx, context.Background())
		require.NoError(tb, err)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.False(tb, stored.IsActive)
		assert.Nil(tb, stored.PricingPlanPeriodID)
		assert.Nil(tb, stored.WillCancelAt, "deactivation should clear pending gateway cancellation")

		active, err := service.IsUserActiveSubscriber(ctx, 402)
		require.NoError(tb, err)
		assert.False(tb, active)
	}, getBillingTestOptions())
}

func TestBillingService_CreateOrUpdateSubscriber_ClearsPastDueStatus(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		pastEnd := time.Now().UTC().Add(-time.Hour)
		subscriber := createSubscriberWithBillingEnd(t, ctx, 601, true, &pastEnd)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("id = ?", subscriber.ID).
			Update("payment_status", pluginCore.PaymentStatusPastDue).Error)

		start := time.Now().UTC()
		end := start.Add(30 * 24 * time.Hour)
		err := service.CreateOrUpdateSubscriber(
			context.Background(), subscriber.UserID, subscriber.GatewayType,
			subscriber.ExternalID, subscriber.SubscriptionID, true, nil,
			pluginCore.WithBillingPeriodStart(&start),
			pluginCore.WithBillingPeriodEnd(&end),
		)
		require.NoError(tb, err)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.PaymentStatusSucceeded, stored.PaymentStatus)
	}, getBillingTestOptions())
}

func TestBillingService_DeactivateExpiredSubscriber_SkipsRenewedSnapshot(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		expiredEnd := now.Add(-subscription.GracePeriodDefault() - time.Hour)
		subscriber := createSubscriberWithBillingEnd(t, ctx, 602, true, &expiredEnd)

		// Simulate a renewal between the expiration query and deactivation.
		renewedEnd := now.Add(30 * 24 * time.Hour)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("id = ?", subscriber.ID).
			Update("billing_period_end", renewedEnd).Error)

		deactivated, err := service.DeactivateExpiredSubscriber(ctx, subscriber.ID, subscriber.GatewayType, now)
		require.NoError(tb, err)
		assert.False(tb, deactivated)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive)
		assert.NotNil(tb, stored.BillingPeriodEnd)
		assert.WithinDuration(tb, renewedEnd, *stored.BillingPeriodEnd, time.Second)
		mockQuota.AssertNotCalled(tb, "ResetUserQuotaPlan", mock.Anything, mock.Anything)
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_QuotaResetFailureRetriesNextRun(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		expiredEnd := time.Now().UTC().Add(-subscription.GracePeriodDefault() - time.Hour)
		subscriber := createSubscriberWithBillingEnd(t, ctx, 701, true, &expiredEnd)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("id = ?", subscriber.ID).
			Update("pricing_plan_period_id", 1).Error)

		mockQuota.EXPECT().ResetUserQuotaPlan(mock.Anything, uint(701)).
			Return(errors.New("quota unavailable")).Once()
		mockQuota.EXPECT().ResetUserQuotaPlan(mock.Anything, uint(701)).
			Return(nil).Once()

		err := NewSubscriptionExpirationJob().Run(ctx, context.Background())
		require.NoError(tb, err)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive, "failed quota reset must roll back deactivation")
		assert.NotNil(tb, stored.PricingPlanPeriodID)

		err = NewSubscriptionExpirationJob().Run(ctx, context.Background())
		require.NoError(tb, err)

		stored, err = service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.False(tb, stored.IsActive)
		assert.Nil(tb, stored.PricingPlanPeriodID)
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_MixedExpiredAndFuture(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		withinGraceEnd := now.Add(-time.Hour)
		expiredEnd := now.Add(-subscription.GracePeriodDefault() - time.Hour)
		futureEnd := now.Add(time.Hour)

		withinGrace := createSubscriberWithBillingEnd(t, ctx, 501, true, &withinGraceEnd)
		expired := createSubscriberWithBillingEnd(t, ctx, 502, true, &expiredEnd)
		future := createSubscriberWithBillingEnd(t, ctx, 503, true, &futureEnd)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).
			Where("id = ?", expired.ID).
			Update("pricing_plan_period_id", 1).Error)

		mockQuota.EXPECT().ResetUserQuotaPlan(mock.Anything, uint(502)).Return(nil).Once()

		err := NewSubscriptionExpirationJob().Run(ctx, context.Background())
		require.NoError(tb, err)

		storedWithinGrace, err := service.GetSubscriberByID(ctx, withinGrace.ID)
		require.NoError(tb, err)
		assert.True(tb, storedWithinGrace.IsActive)
		assert.Equal(tb, pluginCore.PaymentStatusPastDue, storedWithinGrace.PaymentStatus)

		storedExpired, err := service.GetSubscriberByID(ctx, expired.ID)
		require.NoError(tb, err)
		assert.False(tb, storedExpired.IsActive)

		storedFuture, err := service.GetSubscriberByID(ctx, future.ID)
		require.NoError(tb, err)
		assert.True(tb, storedFuture.IsActive)
		assert.Equal(tb, "succeeded", storedFuture.PaymentStatus)
	}, getBillingTestOptions())
}
