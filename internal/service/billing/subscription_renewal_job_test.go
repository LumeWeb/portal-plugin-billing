package billing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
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

func createRenewableSubscription(t *testing.T, ctx core.Context, userID uint, periodID uint, end time.Time) *models.Subscriber {
	t.Helper()

	start := end.AddDate(0, -1, 0)
	subscriber := &models.Subscriber{
		UserID:              userID,
		GatewayType:         "portal",
		IsActive:            true,
		PricingPlanPeriodID: &periodID,
		BillingPeriodStart:  &start,
		BillingPeriodEnd:    &end,
		PaymentStatus:       "succeeded",
	}
	require.NoError(t, ctx.DB().Create(subscriber).Error)
	return subscriber
}

func seedCredit(t *testing.T, ctx core.Context, userID uint64, amount int64) {
	t.Helper()

	credit := &models.CreditModel{
		ID:            uuid.New(),
		UserID:        userID,
		Amount:        decimal.NewFromInt(amount),
		Type:          pluginCore.TransactionTypeTime,
		Direction:     "credit",
		ReferenceID:   uuid.New().String(),
		ReferenceType: "test.seed",
		Description:   "test seed balance",
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}
	require.NoError(t, ctx.DB().Create(credit).Error)
}

func createRenewalPeriod(t *testing.T, ctx core.Context, planID uint, price float64, quotaPlanID uint) *models.PricingPlanPeriod {
	t.Helper()

	period := &models.PricingPlanPeriod{
		PricingPlanID: planID,
		Cadence:       string(subscription.CadenceMonthly),
		PriceUSD:      price,
		QuotaPlanID:   quotaPlanID,
	}
	require.NoError(t, ctx.DB().Create(period).Error)
	return period
}

func getTestBalance(t *testing.T, ctx core.Context, userID uint64) decimal.Decimal {
	t.Helper()

	var view models.CreditsBalanceView
	require.NoError(t, ctx.DB().Where("user_id = ?", userID).First(&view).Error)
	return view.Balance
}

func countRenewalDebits(t *testing.T, ctx core.Context, userID uint64) int64 {
	t.Helper()

	var count int64
	require.NoError(t, ctx.DB().Model(&models.CreditModel{}).
		Where("user_id = ? AND reference_type = ? AND direction = ?", userID, pluginCore.ReferenceTypeSubscriptionRenewal, "debit").
		Count(&count).Error)
	return count
}

func TestNewSubscriptionRenewalJob(t *testing.T) {
	job := NewSubscriptionRenewalJob()

	assert.NotNil(t, job)
	assert.NotEmpty(t, job.ID())
	assert.Equal(t, core.JobOriginPlugin, job.Origin())
	assert.Equal(t, SubscriptionRenewalJobSourceID, job.SourceID())
	assert.Equal(t, "Billing Subscription Renewal", job.DisplayName())
	assert.Equal(t, SubscriptionRenewalJobType, job.Type())
}

func TestSubscriptionRenewalJobConstants(t *testing.T) {
	assert.Equal(t, "billing", SubscriptionRenewalJobSourceID)
	assert.Equal(t, "plugin.billing.subscription_renewal", SubscriptionRenewalJobType)
}

func TestBillingService_RenewSubscriptionFromBalance_Funded(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 41, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 601, period.ID, oldEnd)
		seedCredit(t, ctx, 601, 100)

		mockQuota.EXPECT().AssignUserToPlan(mock.Anything, uint(601), uint(7)).Return(nil).Once()

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		require.NotNil(tb, result)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusRenewed, result.Status)
		assert.True(tb, result.Amount.Equal(decimal.NewFromInt(10)))
		assert.Equal(tb, uint(41), result.PlanID)
		assert.Equal(tb, period.ID, result.PeriodID)

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive)
		assert.Equal(tb, "succeeded", stored.PaymentStatus)
		require.NotNil(tb, stored.BillingPeriodStart)
		require.NotNil(tb, stored.BillingPeriodEnd)
		assert.True(tb, stored.BillingPeriodStart.Equal(now))
		assert.True(tb, stored.BillingPeriodEnd.Equal(now.AddDate(0, 1, 0)))

		assert.Equal(tb, int64(1), countRenewalDebits(t, ctx, 601))
		assert.True(tb, getTestBalance(t, ctx, 601).Equal(decimal.NewFromInt(90)))
	}, getBillingTestOptions())
}

func TestSubscriptionRenewalJob_DoesNotDoubleDebit(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 42, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 602, period.ID, oldEnd)
		seedCredit(t, ctx, 602, 100)

		mockQuota.EXPECT().AssignUserToPlan(mock.Anything, uint(602), uint(7)).Return(nil).Once()

		require.NoError(tb, NewSubscriptionRenewalJob().Run(ctx, context.Background()))
		require.NoError(tb, NewSubscriptionRenewalJob().Run(ctx, context.Background()))

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusNotDue, result.Status)

		assert.Equal(tb, int64(1), countRenewalDebits(t, ctx, 602))
		assert.True(tb, getTestBalance(t, ctx, 602).Equal(decimal.NewFromInt(90)))
	}, getBillingTestOptions())
}

func TestBillingService_RenewSubscriptionFromBalance_SkipsConcurrentWebhookRenewal(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		futureEnd := now.AddDate(0, 1, 0)
		period := createRenewalPeriod(t, ctx, 43, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 603, period.ID, oldEnd)
		seedCredit(t, ctx, 603, 100)

		// Simulate a webhook renewal landing after the job selected the row.
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).Where("id = ?", subscriber.ID).
			Updates(map[string]any{"billing_period_start": oldEnd, "billing_period_end": futureEnd}).Error)

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusNotDue, result.Status)
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 603))
	}, getBillingTestOptions())
}

func TestSubscriptionRenewalJob_UnderfundedMarksPastDueWithoutDebit(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 44, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 604, period.ID, oldEnd)
		seedCredit(t, ctx, 604, 5)

		require.NoError(tb, NewSubscriptionRenewalJob().Run(ctx, context.Background()))

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive)
		assert.Equal(tb, pluginCore.PaymentStatusPastDue, stored.PaymentStatus)
		assert.True(tb, stored.BillingPeriodEnd.Equal(oldEnd))
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 604))
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_RenewalErrorStillMarksPastDue(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 51, 10, 7)
		require.NoError(tb, ctx.DB().Model(&models.PricingPlanPeriod{}).
			Where("id = ?", period.ID).
			Update("cadence", "invalid").Error)
		subscriber := createRenewableSubscription(t, ctx, 611, period.ID, oldEnd)
		seedCredit(t, ctx, 611, 100)

		require.NoError(tb, NewSubscriptionExpirationJob().Run(ctx, context.Background()))

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive)
		assert.Equal(tb, pluginCore.PaymentStatusPastDue, stored.PaymentStatus)
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 611))
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_RenewsFundedSubscription(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 45, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 605, period.ID, oldEnd)
		seedCredit(t, ctx, 605, 10)

		mockQuota.EXPECT().AssignUserToPlan(mock.Anything, uint(605), uint(7)).Return(nil).Once()

		require.NoError(tb, NewSubscriptionExpirationJob().Run(ctx, context.Background()))

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.True(tb, stored.IsActive)
		assert.Equal(tb, "succeeded", stored.PaymentStatus)
		require.NotNil(tb, stored.BillingPeriodEnd)
		assert.True(tb, stored.BillingPeriodEnd.After(now))
		assert.Equal(tb, int64(1), countRenewalDebits(t, ctx, 605))
	}, getBillingTestOptions())
}

func TestSubscriptionExpirationJob_UnderfundedAfterGraceDeactivatesAndResetsQuota(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-subscription.GracePeriodDefault() - time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 46, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 606, period.ID, oldEnd)
		seedCredit(t, ctx, 606, 5)

		mockQuota.EXPECT().ResetUserQuotaPlan(mock.Anything, uint(606)).Return(nil).Once()

		require.NoError(tb, NewSubscriptionExpirationJob().Run(ctx, context.Background()))

		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.False(tb, stored.IsActive)
		assert.Nil(tb, stored.PricingPlanPeriodID)
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 606))
	}, getBillingTestOptions())
}

func TestRenewSubscriptionFromBalance_SkipsGatewayManagedSubscription(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 49, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 609, period.ID, oldEnd)
		seedCredit(t, ctx, 609, 100)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).Where("id = ?", subscriber.ID).
			Updates(map[string]any{
				"external_id":     "cus_gateway",
				"subscription_id": "sub_gateway",
			}).Error)

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusNotRenewable, result.Status)
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 609))
	}, getBillingTestOptions())
}

func TestRenewSubscriptionFromBalance_ZeroQuotaPlanDoesNotReset(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 50, 10, 0)
		subscriber := createRenewableSubscription(t, ctx, 610, period.ID, oldEnd)
		seedCredit(t, ctx, 610, 100)

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusRenewed, result.Status)
		mockQuota.AssertNotCalled(tb, "ResetUserQuotaPlan", mock.Anything, mock.Anything)
		mockQuota.AssertNotCalled(tb, "AssignUserToPlan", mock.Anything, mock.Anything, mock.Anything)
	}, getBillingTestOptions())
}

func TestRenewSubscriptionFromBalance_RollingPeriod(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		days := 14
		period := &models.PricingPlanPeriod{
			PricingPlanID: 47,
			Cadence:       string(subscription.CadenceRolling),
			PriceUSD:      10,
			QuotaPlanID:   7,
			RollingDays:   &days,
		}
		require.NoError(tb, ctx.DB().Create(period).Error)
		subscriber := createRenewableSubscription(t, ctx, 607, period.ID, oldEnd)
		seedCredit(t, ctx, 607, 10)

		mockQuota.EXPECT().AssignUserToPlan(mock.Anything, uint(607), uint(7)).Return(nil).Once()

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusRenewed, result.Status)
		require.NotNil(tb, result.BillingPeriodEnd)
		assert.True(tb, result.BillingPeriodEnd.Equal(now.AddDate(0, 0, 14)))
	}, getBillingTestOptions())
}

func TestRenewSubscriptionFromBalance_RejectsPriceOutsideLedgerBounds(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 52, 0.5, 7)
		subscriber := createRenewableSubscription(t, ctx, 612, period.ID, oldEnd)
		seedCredit(t, ctx, 612, 100)

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusNotRenewable, result.Status)
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 612))
	}, getBillingTestOptions())
}

func TestRenewSubscriptionFromBalance_TopUpDuringGraceRetries(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)
		mockQuota := core.GetService[*quotaCore.MockQuotaService](ctx, quotaCore.QUOTA_SERVICE)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 53, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 613, period.ID, oldEnd)

		// First sweep cannot fund the renewal.
		require.NoError(tb, NewSubscriptionRenewalJob().Run(ctx, context.Background()))
		stored, err := service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.PaymentStatusPastDue, stored.PaymentStatus)

		// A top-up during grace must be picked up by the next sweep.
		seedCredit(t, ctx, 613, 10)
		mockQuota.EXPECT().AssignUserToPlan(mock.Anything, uint(613), uint(7)).Return(nil).Once()
		require.NoError(tb, NewSubscriptionRenewalJob().Run(ctx, context.Background()))

		stored, err = service.GetSubscriberByID(ctx, subscriber.ID)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.PaymentStatusSucceeded, stored.PaymentStatus)
		assert.True(tb, stored.BillingPeriodEnd.After(oldEnd))
		assert.Equal(tb, int64(1), countRenewalDebits(t, ctx, 613))
	}, getBillingTestOptions())
}

func TestRenewSubscriptionFromBalance_SkipsWillCancel(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		service := core.GetService[pluginCore.BillingService](ctx, pluginCore.BILLING_SERVICE)
		require.NotNil(tb, service)

		now := time.Now().UTC()
		oldEnd := now.Add(-time.Hour).Truncate(time.Second)
		period := createRenewalPeriod(t, ctx, 48, 10, 7)
		subscriber := createRenewableSubscription(t, ctx, 608, period.ID, oldEnd)
		seedCredit(t, ctx, 608, 100)
		require.NoError(tb, ctx.DB().Model(&models.Subscriber{}).Where("id = ?", subscriber.ID).
			Update("will_cancel_at", oldEnd).Error)

		result, err := service.RenewSubscriptionFromBalance(ctx, subscriber.ID, now)
		require.NoError(tb, err)
		assert.Equal(tb, pluginCore.SubscriptionRenewalStatusNotRenewable, result.Status)
		assert.Equal(tb, int64(0), countRenewalDebits(t, ctx, 608))
	}, getBillingTestOptions())
}
