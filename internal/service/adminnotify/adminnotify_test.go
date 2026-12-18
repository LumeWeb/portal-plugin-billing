package adminnotify

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal-plugin-billing/internal"
	billingModels "go.lumeweb.com/portal-plugin-billing/internal/db/models"
	billingEvent "go.lumeweb.com/portal-plugin-billing/internal/event"
	"go.lumeweb.com/portal/core"
	coreTesting "go.lumeweb.com/portal/core/testing"
	mocks "go.lumeweb.com/portal/core/testing/mocks"
	portalModels "go.lumeweb.com/portal/db/models"
)

// getAdminNotifyTestOptions builds a test environment with the adminnotify
// service registered and a mocked pricing service. The mailer and user
// services are provided as mocks by the test harness itself.
func getAdminNotifyTestOptions() coreTesting.TestContextBuilderOption {
	return coreTesting.NewMockPluginBuilder(internal.PLUGIN_NAME).
		WithService(ServiceID, NewAdminNotifyService).
		WithMockServiceFactory(pluginCore.PRICING_SERVICE, pluginCore.NewMockPricingService).
		WithServiceConfig(pluginCore.PRICING_SERVICE, coreTesting.NewConfigBuilder().Build()).
		BuilderOption()
}

// sentEmail records one TemplateSend invocation for assertions.
type sentEmail struct {
	template string
	to       string
	bodyVars core.MailerTemplateData
}

// expectMailer captures every TemplateSend call on the harness-provided
// mocked mailer and forwards them to a channel so async dispatches can be
// observed.
func expectMailer(tb coreTesting.TB, ctx coreTesting.TestContext) chan sentEmail {
	mockMailer := core.GetService[*mocks.MockMailerService](ctx, core.MAILER_SERVICE)
	require.NotNil(tb, mockMailer, "mailer mock service should be registered by the harness")

	ch := make(chan sentEmail, 32)
	mockMailer.EXPECT().TemplateSend(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(template string, subjectVars core.MailerTemplateData, bodyVars core.MailerTemplateData, to string) {
			ch <- sentEmail{template: template, to: to, bodyVars: bodyVars}
		}).
		Return(nil).
		Maybe()

	return ch
}

// expectNoUserLookup tolerates user enrichment without asserting on it.
func expectNoUserLookup(tb coreTesting.TB, ctx coreTesting.TestContext) {
	mockUsers := core.GetService[*coreTesting.MockUserService](ctx, core.USER_SERVICE)
	require.NotNil(tb, mockUsers, "user service should be registered by the harness")
	mockUsers.EXPECT().AccountExists(mock.Anything, mock.Anything).Return(false, nil, nil).Maybe()
}

// expectNoPlanLookup tolerates plan-name enrichment without asserting on it.
func expectNoPlanLookup(tb coreTesting.TB, ctx coreTesting.TestContext) {
	mockPricing := core.GetService[*pluginCore.MockPricingService](ctx, pluginCore.PRICING_SERVICE)
	require.NotNil(tb, mockPricing, "pricing mock service should be registered")
	mockPricing.EXPECT().GetPricingPlan(mock.Anything, mock.Anything).Return(nil, nil).Maybe()
}

// seedUsers creates two admin accounts and one regular user.
func seedUsers(tb coreTesting.TB, ctx coreTesting.TestContext) {
	require.NoError(tb, ctx.DB().Create(&portalModels.User{
		Email:    "admin1@example.com",
		Role:     core.ACCESS_ADMIN_ROLE,
		Verified: true,
	}).Error)
	require.NoError(tb, ctx.DB().Create(&portalModels.User{
		Email:    "admin2@example.com",
		Role:     core.ACCESS_ADMIN_ROLE,
		Verified: true,
	}).Error)
	require.NoError(tb, ctx.DB().Create(&portalModels.User{
		Email:    "user@example.com",
		Role:     "user",
		Verified: true,
	}).Error)
}

// collectEmails waits for exactly want emails, failing the test on timeout.
func collectEmails(tb coreTesting.TB, ch chan sentEmail, want int) []sentEmail {
	got := make([]sentEmail, 0, want)
	deadline := time.After(3 * time.Second)
	for len(got) < want {
		select {
		case e := <-ch:
			got = append(got, e)
		case <-deadline:
			tb.Fatalf("timed out waiting for %d notification email(s), got %d", want, len(got))
		}
	}
	return got
}

func emailsFor(emails []sentEmail) []string {
	out := make([]string, 0, len(emails))
	for _, e := range emails {
		out = append(out, e.to)
	}
	return out
}

func TestAdminNotify_PaymentCompleted_EmailsAdminsOnly(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		seedUsers(tb, ctx)
		ch := expectMailer(tb, ctx)
		expectNoUserLookup(tb, ctx)

		evt := billingEvent.NewPaymentCompletedEvent(
			context.Background(), 3, decimal.NewFromInt(2000), "stripe", "in_123", "pi_456",
		)
		require.NoError(tb, core.Fire(ctx, billingEvent.EVENT_PAYMENT_COMPLETED, evt))

		emails := collectEmails(tb, ch, 2)
		assert.ElementsMatch(tb, []string{"admin1@example.com", "admin2@example.com"}, emailsFor(emails))
		for _, e := range emails {
			assert.Equal(tb, TemplatePaymentCompleted, e.template)
			assert.Equal(tb, "2000", e.bodyVars["Amount"])
			assert.Equal(tb, "stripe", e.bodyVars["Gateway"])
			assert.Equal(tb, "in_123", e.bodyVars["InvoiceID"])
		}
	}, getAdminNotifyTestOptions())
}

func TestAdminNotify_SubscriptionLifecycle_EmailsAdmins(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		seedUsers(tb, ctx)
		ch := expectMailer(tb, ctx)
		expectNoUserLookup(tb, ctx)
		expectNoPlanLookup(tb, ctx)

		created := billingEvent.NewSubscriptionCreatedEvent(context.Background(), 3, "sub_1", "stripe", 1, 2)
		require.NoError(tb, core.Fire(ctx, billingEvent.EVENT_SUBSCRIPTION_CREATED, created))

		createdEmails := collectEmails(tb, ch, 2)
		assert.ElementsMatch(tb, []string{"admin1@example.com", "admin2@example.com"}, emailsFor(createdEmails))
		for _, e := range createdEmails {
			assert.Equal(tb, TemplateSubscriptionCreated, e.template)
			assert.Equal(tb, "sub_1", e.bodyVars["SubscriptionID"])
		}

		active := billingEvent.NewSubscriptionActiveEvent(context.Background(), 3, "sub_1", "stripe", 1, 2)
		require.NoError(tb, core.Fire(ctx, billingEvent.EVENT_SUBSCRIPTION_ACTIVE, active))

		activeEmails := collectEmails(tb, ch, 2)
		for _, e := range activeEmails {
			assert.Equal(tb, TemplateSubscriptionActive, e.template)
		}

		cancelled := billingEvent.NewSubscriptionCancelledEvent(context.Background(), 3, "sub_1", "stripe", 1)
		require.NoError(tb, core.Fire(ctx, billingEvent.EVENT_SUBSCRIPTION_CANCELLED, cancelled))

		cancelledEmails := collectEmails(tb, ch, 2)
		for _, e := range cancelledEmails {
			assert.Equal(tb, TemplateSubscriptionCancelled, e.template)
		}
	}, getAdminNotifyTestOptions())
}

func TestAdminNotify_OnlyAdminsReceive_RegularUserExcluded(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		// Only a regular user exists — no admins to notify.
		require.NoError(tb, ctx.DB().Create(&portalModels.User{
			Email:    "user@example.com",
			Role:     "user",
			Verified: true,
		}).Error)

		ch := expectMailer(tb, ctx)
		expectNoUserLookup(tb, ctx)

		evt := billingEvent.NewPaymentCompletedEvent(
			context.Background(), 3, decimal.NewFromInt(2000), "stripe", "in_123", "pi_456",
		)
		require.NoError(tb, core.Fire(ctx, billingEvent.EVENT_PAYMENT_COMPLETED, evt))

		// Give any (incorrect) dispatch a chance to run, then assert silence.
		time.Sleep(300 * time.Millisecond)
		assert.Empty(tb, ch, "no admin recipients exist, so no email should be sent")
	}, getAdminNotifyTestOptions())
}

func TestAdminNotify_SubscriptionCreated_EnrichesUserAndPlan(t *testing.T) {
	coreTesting.RunTestCaseWithDB(t, func(tb coreTesting.TB, ctx coreTesting.TestContext) {
		seedUsers(tb, ctx)
		ch := expectMailer(tb, ctx)

		mockUsers := core.GetService[*coreTesting.MockUserService](ctx, core.USER_SERVICE)
		mockUsers.EXPECT().AccountExists(mock.Anything, uint(3)).
			Return(true, &portalModels.User{
				Email:     "user@example.com",
				FirstName: "Test",
				LastName:  "User",
			}, nil).Once()

		mockPricing := core.GetService[*pluginCore.MockPricingService](ctx, pluginCore.PRICING_SERVICE)
		mockPricing.EXPECT().GetPricingPlan(mock.Anything, uint(1)).
			Return(&billingModels.PricingPlan{Name: "Pro Plan"}, nil).Once()

		created := billingEvent.NewSubscriptionCreatedEvent(context.Background(), 3, "sub_1", "stripe", 1, 2)
		require.NoError(tb, core.Fire(ctx, billingEvent.EVENT_SUBSCRIPTION_CREATED, created))

		emails := collectEmails(tb, ch, 2)
		for _, e := range emails {
			assert.Equal(tb, TemplateSubscriptionCreated, e.template)
			assert.Equal(tb, "user@example.com", e.bodyVars["UserEmail"])
			assert.Equal(tb, "Test User", e.bodyVars["UserName"])
			assert.Equal(tb, "Pro Plan", e.bodyVars["PlanName"])
		}
	}, getAdminNotifyTestOptions())
}
