package billing

import (
	"embed"
	"fmt"

	"go.lumeweb.com/portal-plugin-billing/build"
	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal-plugin-billing/internal"
	"go.lumeweb.com/portal-plugin-billing/internal/api"
	"go.lumeweb.com/portal-plugin-billing/internal/config"
	"go.lumeweb.com/portal-plugin-billing/internal/db/migrations"
	"go.lumeweb.com/portal-plugin-billing/internal/db/models"
	adminnotify "go.lumeweb.com/portal-plugin-billing/internal/service/adminnotify"
	billing "go.lumeweb.com/portal-plugin-billing/internal/service/billing"
	"go.lumeweb.com/portal-plugin-billing/internal/service/credit"
	"go.lumeweb.com/portal-plugin-billing/internal/service/pricing"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/service"
	portal_plugin_billing "go.lumeweb.com/web/go/portal-plugin-billing"
)

//go:embed templates/*
var mailerTemplates embed.FS

const PRICING_SERVICE = "billing.pricing"

func GetPluginInfo() core.PluginInfo {
	templates, err := service.MailerTemplatesFromEmbed(&mailerTemplates, "")
	if err != nil {
		panic(err)
	}

	return core.PluginInfo{
		ID:              internal.PLUGIN_NAME,
		Version:         build.GetInfo(),
		Depends:         []string{"dashboard", "quota"},
		MailerTemplates: templates,
		Services: func() ([]core.ServiceInfo, error) {
			return []core.ServiceInfo{
				{ID: internal.PLUGIN_NAME, Factory: billing.NewBillingService, Depends: []string{PRICING_SERVICE, pluginCore.CREDIT_SERVICE}},
				{ID: PRICING_SERVICE, Factory: pricing.NewPricingService},
				{ID: pluginCore.CREDIT_SERVICE, Factory: credit.NewCreditService},
				{ID: adminnotify.ServiceID, Factory: adminnotify.NewAdminNotifyService},
			}, nil
		},
		APIExtensions: func(ctx core.Context) ([]core.APIExtensionFactory, error) {
			return []core.APIExtensionFactory{
				api.NewAPIExtension(),
				api.NewAdminExtension(),
			}, nil
		},
		Meta: func(ctx core.Context, builder core.PortalMetaBuilder) error {
			cfg := core.GetServiceConfig[*config.ServiceConfig](ctx, pluginCore.BILLING_SERVICE)
			plugin, err := builder.Plugin(internal.PLUGIN_NAME)
			if err != nil {
				return fmt.Errorf("failed to get plugin meta builder for billing: %w", err)
			}

			plugin.AddMeta("stripe_publishable_key", cfg.Stripe.PublishableKey)

			return nil
		},
		Models: []any{
			&models.WebhookEvent{},
			&models.Subscriber{},
			&models.PricingPlan{},
			&models.PriceLine{},
			&models.PriceLinePlan{},
			&models.PriceLineAssignment{},
			&models.GatewayProductMapping{},
			&models.CreditModel{},
			&models.CreditActiveView{},
			&models.CreditsBalanceView{},
			&models.PricingPlanPeriod{},
			&models.SubscriptionHistory{},
		},
		Migrations: core.DBMigration{
			core.DB_TYPE_MYSQL:  migrations.GetMySQL(),
			core.DB_TYPE_SQLITE: migrations.GetSQLite(),
		},
		CronJobs: []core.PluginCronJob{
			{
				Name: "sync_pricing_plan",
				Factory: func() (core.CronJob, error) {
					return pricing.NewSyncPricingPlanJob(), nil
				},
			},
			{
				Name: "cancellation_reconciliation",
				Factory: func() (core.CronJob, error) {
					return billing.NewCancellationReconciliationJob(), nil
				},
			},
			{
				Name: "subscription_renewal",
				Factory: func() (core.CronJob, error) {
					return billing.NewSubscriptionRenewalJob(), nil
				},
			},
			{
				Name: "subscription_expiration",
				Factory: func() (core.CronJob, error) {
					return billing.NewSubscriptionExpirationJob(), nil
				},
			},
		},
		WebBundles: core.NewWebBundles(core.NewWebBundle(portal_plugin_billing.GetFS(), core.WithWebBundleTargetApps("dashboard"))),
	}
}

func init() {
	core.RegisterPlugin(GetPluginInfo())
}
