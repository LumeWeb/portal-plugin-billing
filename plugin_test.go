package billing

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	adminnotify "go.lumeweb.com/portal-plugin-billing/internal/service/adminnotify"
	"go.lumeweb.com/portal/core"
)

// render executes a registered template's subject and body with the given
// variables, mirroring how the portal mailer renders emails.
func render(t *testing.T, info core.PluginInfo, name string, subjectVars, bodyVars core.MailerTemplateData) (string, string) {
	t.Helper()
	tpl, ok := info.MailerTemplates[name]
	require.True(t, ok, "mailer template %q must be declared", name)
	require.NotNil(t, tpl.Subject(), "template %q needs a subject", name)
	require.NotNil(t, tpl.Body(), "template %q needs a body", name)

	var subject, body strings.Builder
	require.NoError(t, tpl.Subject().Execute(&subject, subjectVars))
	require.NoError(t, tpl.Body().Execute(&body, bodyVars))
	return subject.String(), body.String()
}

// TestGetPluginInfo_RegistersBillingMailerTemplates verifies the plugin
// declares its admin notification email templates so the portal mailer
// registers them at boot.
func TestGetPluginInfo_RegistersBillingMailerTemplates(t *testing.T) {
	info := GetPluginInfo()

	require.NotNil(t, info.MailerTemplates, "billing plugin must declare mailer templates")
	assert.Len(t, info.MailerTemplates, 4)

	for _, name := range []string{
		adminnotify.TemplatePaymentCompleted,
		adminnotify.TemplateSubscriptionCreated,
		adminnotify.TemplateSubscriptionActive,
		adminnotify.TemplateSubscriptionCancelled,
	} {
		tpl, ok := info.MailerTemplates[name]
		require.True(t, ok, "mailer template %q must be declared", name)
		require.NotNil(t, tpl.Subject(), "template %q needs a subject", name)
		require.NotNil(t, tpl.Body(), "template %q needs a body", name)
	}
}

func TestPaymentCompletedTemplate_Renders(t *testing.T) {
	info := GetPluginInfo()

	subject, body := render(t, info, adminnotify.TemplatePaymentCompleted,
		core.MailerTemplateData{"Amount": "20"},
		core.MailerTemplateData{
			"Amount":     "20",
			"Gateway":    "stripe",
			"UserEmail":  "user@example.com",
			"InvoiceID":  "in_123",
			"ExternalID": "pi_456",
			"PaidAt":     "2026-12-18T12:00:00Z",
		})

	assert.Contains(t, subject, "20")
	assert.Contains(t, body, "stripe")
	assert.Contains(t, body, "user@example.com")
	assert.Contains(t, body, "in_123")
	assert.Contains(t, body, "2026-12-18T12:00:00Z")
}

func TestPaymentCompletedTemplate_FallsBackToUserID(t *testing.T) {
	info := GetPluginInfo()

	_, body := render(t, info, adminnotify.TemplatePaymentCompleted,
		core.MailerTemplateData{"Amount": "20"},
		core.MailerTemplateData{"Amount": "20", "UserID": uint(7)},
	)

	assert.Contains(t, body, "User ID: 7")
}

func TestSubscriptionCreatedTemplate_Renders(t *testing.T) {
	info := GetPluginInfo()

	subject, body := render(t, info, adminnotify.TemplateSubscriptionCreated,
		core.MailerTemplateData{"SubscriptionID": "sub_1"},
		core.MailerTemplateData{
			"SubscriptionID": "sub_1",
			"Gateway":        "stripe",
			"PlanName":       "Pro Plan",
			"UserEmail":      "user@example.com",
			"Timestamp":      "2026-12-18T12:00:00Z",
		})

	assert.Contains(t, subject, "sub_1")
	assert.Contains(t, body, "Pro Plan")
	assert.Contains(t, body, "user@example.com")
}

func TestSubscriptionCreatedTemplate_FallsBackToIDs(t *testing.T) {
	info := GetPluginInfo()

	_, body := render(t, info, adminnotify.TemplateSubscriptionCreated,
		core.MailerTemplateData{"SubscriptionID": "sub_1"},
		core.MailerTemplateData{
			"SubscriptionID": "sub_1",
			"PlanID":         uint(5),
			"UserID":         uint(7),
		},
	)

	assert.Contains(t, body, "Plan ID: 5")
	assert.Contains(t, body, "User ID: 7")
}

func TestSubscriptionActiveTemplate_Renders(t *testing.T) {
	info := GetPluginInfo()

	subject, body := render(t, info, adminnotify.TemplateSubscriptionActive,
		core.MailerTemplateData{"SubscriptionID": "sub_1"},
		core.MailerTemplateData{
			"SubscriptionID": "sub_1",
			"Gateway":        "stripe",
			"PlanName":       "Pro Plan",
			"UserEmail":      "user@example.com",
			"Timestamp":      "2026-12-18T12:00:00Z",
		})

	assert.Contains(t, subject, "sub_1")
	assert.Contains(t, body, "Pro Plan")
	assert.Contains(t, body, "user@example.com")
}

func TestSubscriptionCancelledTemplate_Renders(t *testing.T) {
	info := GetPluginInfo()

	subject, body := render(t, info, adminnotify.TemplateSubscriptionCancelled,
		core.MailerTemplateData{"SubscriptionID": "sub_1"},
		core.MailerTemplateData{
			"SubscriptionID": "sub_1",
			"Gateway":        "stripe",
			"PlanName":       "Pro Plan",
			"UserEmail":      "user@example.com",
			"Timestamp":      "2026-12-18T12:00:00Z",
		})

	assert.Contains(t, subject, "sub_1")
	assert.Contains(t, body, "Pro Plan")
	assert.Contains(t, body, "user@example.com")
}
