// Package adminnotify emails platform administrators when significant billing
// events occur (completed payments, subscription lifecycle).
//
// It reuses the portal mailer service: templates are declared in the plugin's
// templates/ directory and registered via PluginInfo.MailerTemplates at boot.
// Sends are dispatched off the billing event path so a slow SMTP server can
// never block webhook or job processing.
package adminnotify

import (
	"context"
	"fmt"
	"strings"
	"time"

	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal-plugin-billing/internal"
	billingEvent "go.lumeweb.com/portal-plugin-billing/internal/event"
	"go.lumeweb.com/portal/core"
	portalModels "go.lumeweb.com/portal/db/models"
	"go.lumeweb.com/portal/event"
	"go.uber.org/zap"
)

// ServiceID is the service ID of the billing admin notification service.
const ServiceID = internal.PLUGIN_NAME + ".adminnotify"

// Mailer template names. The templates live in the plugin's templates/
// directory as <name>_subject.tpl / <name>_body.tpl.
const (
	TemplatePaymentCompleted      = "billing_payment_completed"
	TemplateSubscriptionCreated   = "billing_subscription_created"
	TemplateSubscriptionActive    = "billing_subscription_active"
	TemplateSubscriptionCancelled = "billing_subscription_cancelled"
)

// maxConcurrentNotifications bounds concurrent notification deliveries so a
// webhook burst or a slow SMTP server cannot pile up unbounded goroutines, each
// briefly holding a pooled DB connection for the recipient lookup.
const maxConcurrentNotifications = 8

var _ core.Service = (*AdminNotifyService)(nil)

// AdminNotifyService listens to billing events and emails administrators.
type AdminNotifyService struct {
	*core.BaseComponent
	mailer     core.MailerService
	userSvc    core.UserService
	pricingSvc pluginCore.PricingService
	sendSem    chan struct{}
}

// NewAdminNotifyService creates the service and registers billing event
// listeners once boot startup functions have completed.
func NewAdminNotifyService() (core.Service, []core.ContextBuilderOption, error) {
	service := &AdminNotifyService{sendSem: make(chan struct{}, maxConcurrentNotifications)}
	return service, core.ContextOptions(
		core.ContextWithStartupFunc(func(ctx core.Context) error {
			event.OnBootStartupFuncsCompleted(ctx, func(c core.Context, ctx context.Context) error {
				return service.registerListeners(c)
			})
			return nil
		}),
	), nil
}

// ID returns the service ID.
func (s *AdminNotifyService) ID() string {
	return ServiceID
}

// registerListeners resolves dependencies and subscribes to billing events.
func (s *AdminNotifyService) registerListeners(c core.Context) error {
	s.mailer = core.GetService[core.MailerService](c, core.MAILER_SERVICE)
	if s.mailer == nil {
		// Never fail boot over notifications; just stay silent.
		s.Logger().Warn("mailer service unavailable; billing admin notifications disabled")
		return nil
	}
	s.userSvc = core.GetService[core.UserService](c, core.USER_SERVICE)
	s.pricingSvc = core.GetService[pluginCore.PricingService](c, pluginCore.PRICING_SERVICE)

	billingEvent.OnPaymentCompleted(c, func(ctx context.Context, evt billingEvent.PaymentCompletedEvent) error {
		body := s.baseVars(ctx, evt.UserID)
		amount := evt.Amount.String()
		body["Amount"] = amount
		body["Gateway"] = evt.Gateway
		body["InvoiceID"] = evt.InvoiceID
		body["ExternalID"] = evt.ExternalID
		body["PaidAt"] = evt.PaidAt.Format(time.RFC3339)
		s.dispatch(ctx, TemplatePaymentCompleted, core.MailerTemplateData{"Amount": amount}, body)
		return nil
	})

	billingEvent.OnSubscriptionCreated(c, func(ctx context.Context, evt billingEvent.SubscriptionCreatedEvent) error {
		s.notifySubscription(ctx, TemplateSubscriptionCreated, evt.UserID, evt.SubscriptionID, evt.Gateway, evt.PlanID, evt.CreatedAt)
		return nil
	})
	billingEvent.OnSubscriptionActive(c, func(ctx context.Context, evt billingEvent.SubscriptionActiveEvent) error {
		s.notifySubscription(ctx, TemplateSubscriptionActive, evt.UserID, evt.SubscriptionID, evt.Gateway, evt.PlanID, evt.ActivatedAt)
		return nil
	})
	billingEvent.OnSubscriptionCancelled(c, func(ctx context.Context, evt billingEvent.SubscriptionCancelledEvent) error {
		s.notifySubscription(ctx, TemplateSubscriptionCancelled, evt.UserID, evt.SubscriptionID, evt.Gateway, evt.PlanID, evt.CancelledAt)
		return nil
	})

	s.Logger().Info("billing admin notification listeners registered")
	return nil
}

// notifySubscription sends the admin email for a subscription lifecycle event.
func (s *AdminNotifyService) notifySubscription(ctx context.Context, template string, userID uint, subscriptionID, gateway string, planID uint, at time.Time) {
	body := s.baseVars(ctx, userID)
	body["SubscriptionID"] = subscriptionID
	body["Gateway"] = gateway
	body["PlanID"] = planID
	body["Timestamp"] = at.Format(time.RFC3339)
	s.withPlanName(ctx, body, planID)
	s.dispatch(ctx, template, core.MailerTemplateData{"SubscriptionID": subscriptionID}, body)
}

// baseVars resolves the notifying user's email and name. Enrichment is
// best-effort: failures are logged and the notification still goes out.
func (s *AdminNotifyService) baseVars(ctx context.Context, userID uint) core.MailerTemplateData {
	vars := core.MailerTemplateData{"UserID": userID}
	if userID == 0 || s.userSvc == nil {
		return vars
	}

	ok, user, err := s.userSvc.AccountExists(ctx, userID)
	if err != nil {
		s.Logger().Warn("failed to resolve user for billing notification",
			zap.Uint("user_id", userID), zap.Error(err))
		return vars
	}
	if ok && user != nil {
		vars["UserEmail"] = user.Email
		vars["UserName"] = strings.TrimSpace(user.FirstName + " " + user.LastName)
	}
	return vars
}

// withPlanName enriches the variables with the pricing plan name when known.
func (s *AdminNotifyService) withPlanName(ctx context.Context, vars core.MailerTemplateData, planID uint) {
	if planID == 0 || s.pricingSvc == nil {
		return
	}

	plan, err := s.pricingSvc.GetPricingPlan(ctx, planID)
	if err != nil {
		s.Logger().Warn("failed to resolve pricing plan for billing notification",
			zap.Uint("plan_id", planID), zap.Error(err))
		return
	}
	if plan != nil {
		vars["PlanName"] = plan.Name
	}
}

// adminEmails resolves recipients: every admin-role user. This is the
// plugin's only read of the portal users table — scoped, read-only, and
// confined to recipient resolution.
func (s *AdminNotifyService) adminEmails(ctx context.Context) ([]string, error) {
	var emails []string
	if err := s.DB().WithContext(ctx).
		Model(&portalModels.User{}).
		Where("role = ?", core.ACCESS_ADMIN_ROLE).
		Order("email ASC").
		Pluck("email", &emails).Error; err != nil {
		return nil, fmt.Errorf("failed to load admin recipients: %w", err)
	}
	return emails, nil
}

// dispatch sends the notification in a detached goroutine so the billing
// event path is never blocked by SMTP latency. A bounded semaphore caps
// concurrent deliveries; send failures are logged.
func (s *AdminNotifyService) dispatch(ctx context.Context, template string, subjectVars, bodyVars core.MailerTemplateData) {
	go func() {
		s.sendSem <- struct{}{}
		defer func() { <-s.sendSem }()
		detached := context.WithoutCancel(ctx)
		if err := s.send(detached, template, subjectVars, bodyVars); err != nil {
			s.Logger().Error("failed to send billing admin notification",
				zap.String("template", template), zap.Error(err))
		}
	}()
}

// send delivers the notification to every admin recipient. One bad recipient
// must not stop the others.
func (s *AdminNotifyService) send(ctx context.Context, template string, subjectVars, bodyVars core.MailerTemplateData) error {
	recipients, err := s.adminEmails(ctx)
	if err != nil {
		return fmt.Errorf("failed to resolve admin recipients: %w", err)
	}

	for _, email := range recipients {
		if err := s.mailer.TemplateSend(template, subjectVars, bodyVars, email); err != nil {
			s.Logger().Error("failed to send billing admin notification email",
				zap.String("template", template), zap.String("to", email), zap.Error(err))
		}
	}
	return nil
}
