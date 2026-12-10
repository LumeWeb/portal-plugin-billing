package core

import (
	"context"
	"errors"
	"time"

	"github.com/shopspring/decimal"
	"go.lumeweb.com/portal-plugin-billing/internal/db/models"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/queryutil"
)

// Re-export the Subscriber type from internal models for external access
type Subscriber = models.Subscriber

const BILLING_SERVICE = "billing"

// ErrDeactivationQuotaReset marks a deactivation that committed but could not
// clear the user's paid quota plan. Callers may report the completed
// deactivation with a warning instead of treating it as a total failure.
var ErrDeactivationQuotaReset = errors.New("quota reset failed after subscriber deactivation")

// PaymentStatusPastDue marks a subscription whose billing period ended and
// which is currently inside its grace period. Access continues until the grace
// period ends, then the subscription is deactivated.
const PaymentStatusPastDue = "past_due"

// PaymentStatusSucceeded marks a subscription whose payment is current.
const PaymentStatusSucceeded = "succeeded"

// SubscriptionRenewalStatus describes the outcome of a prepaid renewal attempt.
type SubscriptionRenewalStatus string

const (
	// SubscriptionRenewalStatusRenewed means the period was extended and debited.
	SubscriptionRenewalStatusRenewed SubscriptionRenewalStatus = "renewed"
	// SubscriptionRenewalStatusInsufficientFunds means the balance cannot cover
	// the period price; the subscription should enter the grace flow.
	SubscriptionRenewalStatusInsufficientFunds SubscriptionRenewalStatus = "insufficient_funds"
	// SubscriptionRenewalStatusNotDue means the subscription was already renewed
	// or is not currently expired.
	SubscriptionRenewalStatusNotDue SubscriptionRenewalStatus = "not_due"
	// SubscriptionRenewalStatusNotRenewable means the subscription cannot renew
	// from balance (scheduled cancellation, no period, or a free period).
	SubscriptionRenewalStatusNotRenewable SubscriptionRenewalStatus = "not_renewable"
)

// SubscriptionRenewalResult reports a prepaid renewal attempt and the current
// billing period after the attempt.
type SubscriptionRenewalResult struct {
	Status             SubscriptionRenewalStatus
	UserID             uint
	GatewayType        string
	SubscriptionID     string
	PlanID             uint
	PeriodID           uint
	QuotaPlanID        uint
	Amount             decimal.Decimal
	BillingPeriodStart *time.Time
	BillingPeriodEnd   *time.Time
}

// BillingService handles billing operations and webhook processing
type BillingService interface {
	core.Service
	core.Configurable
	// ProcessWebhook processes an incoming webhook from a payment gateway
	ProcessWebhook(ctx context.Context, gatewayType string, signature string, payload []byte) error
	// GetSignatureHeader returns the HTTP header name used for webhook signature verification
	GetSignatureHeader(ctx context.Context, gatewayType string) (string, error)
	// RegisterGateway registers a PaymentGateway with the billing service and returns an error if registration fails.
	RegisterGateway(ctx context.Context, gateway PaymentGateway) error
	// GetGateway returns a registered payment gateway by type
	// Returns pluginCore.ErrGatewayNotFound if the gateway is not registered
	GetGateway(ctx context.Context, gatewayType string) (GatewayIdentity, error)

	// Subscriber management methods
	// CreateOrUpdateSubscriber creates or updates a subscriber record
	// Optional parameters can be passed using WithBillingPeriodStart and WithBillingPeriodEnd
	CreateOrUpdateSubscriber(ctx context.Context, userID uint, gatewayType, externalID, subscriptionID string, isActive bool, pricingPlanPeriodID *uint, opts ...SubscriberOption) error
	// DeactivateSubscriber deactivates a subscriber
	DeactivateSubscriber(ctx context.Context, userID uint, gatewayType string) error
	// DeactivateSubscriberStrict deactivates a subscriber and returns quota reset failures
	DeactivateSubscriberStrict(ctx context.Context, userID uint, gatewayType string) error
	// DeactivateExpiredSubscriber deactivates a subscriber only if its billing
	// period is still expired, returning whether a row was deactivated.
	DeactivateExpiredSubscriber(ctx context.Context, subscriberID uint, gatewayType string, now time.Time) (bool, error)
	// DeactivateSubscriberByID deactivates exactly one subscriber row, leaving
	// other subscriptions for the same user and gateway untouched.
	DeactivateSubscriberByID(ctx context.Context, subscriberID uint, gatewayType string) error
	// GetActiveSubscriber returns an active subscriber for the given user and gateway
	GetActiveSubscriber(ctx context.Context, userID uint, gatewayType string) (*Subscriber, error)
	// GetSubscriberByExternalID returns a subscriber by external ID and gateway type
	GetSubscriberByExternalID(ctx context.Context, externalID, gatewayType string) (*Subscriber, error)
	// GetSubscriberBySubscriptionID returns a subscriber by subscription ID and gateway type
	GetSubscriberBySubscriptionID(ctx context.Context, subscriptionID, gatewayType string) (*Subscriber, error)
	// IsUserActiveSubscriber checks if a user has an active, non-paused paid
	// subscription with any gateway
	IsUserActiveSubscriber(ctx context.Context, userID uint) (bool, error)
	// GetActiveSubscribersByGateway returns all active subscribers for a specific gateway
	GetActiveSubscribersByGateway(ctx context.Context, gatewayType string) ([]Subscriber, error)
	// GetExpiredSubscriptions returns a keyset-paginated batch of active
	// subscribers whose billing period has ended, including those still inside
	// their grace period when not already marked past due.
	GetExpiredSubscriptions(ctx context.Context, now time.Time, afterID uint, limit int) ([]Subscriber, error)
	// RenewSubscriptionFromBalance extends an expired subscription by one period
	// when its ledger balance covers the period price. The subscriber update and
	// debit are committed together and guarded by the previous period end.
	RenewSubscriptionFromBalance(ctx context.Context, subscriberID uint, now time.Time) (*SubscriptionRenewalResult, error)
	// MarkSubscriberPastDue marks an active subscriber as past due without
	// removing access. Used when a billing period ends and grace begins.
	MarkSubscriberPastDue(ctx context.Context, userID uint, gatewayType string) error
	// GetPendingCancellations returns subscribers with pending cancellations
	// for a gateway, including inactive rows whose gateway cancellation has
	// not been reconciled yet.
	GetPendingCancellations(ctx context.Context, gatewayType string, now time.Time) ([]Subscriber, error)
	// GetActiveSubscription returns the first active subscription for a user across all gateways
	GetActiveSubscription(ctx context.Context, userID uint) (*Subscriber, error)
	// GetPausedSubscription returns the subscription for a user that is paused (has paused_at set but not cancelled)
	GetPausedSubscription(ctx context.Context, userID uint) (*Subscriber, error)
	// PauseSubscriber marks a subscriber as paused (is_active=false, paused_at=now)
	PauseSubscriber(ctx context.Context, userID uint, gatewayType string) error
	// ResumeSubscriber marks a paused subscriber as active (is_active=true, paused_at=null)
	ResumeSubscriber(ctx context.Context, userID uint, gatewayType string) error
	// GetSubscriberByID returns a subscriber by database ID
	GetSubscriberByID(ctx context.Context, id uint) (*Subscriber, error)
	// GetSubscribersByUserID returns all subscribers for a specific user
	GetSubscribersByUserID(ctx context.Context, userID uint) ([]Subscriber, error)
	// GetSubscriberByUserAndPeriod returns a subscriber matching the given user ID and
	// pricing plan period ID, regardless of active status. This allows lookups of
	// cancelled or inactive subscriptions needed for proration verification.
	GetSubscriberByUserAndPeriod(ctx context.Context, userID uint, periodID uint) (*Subscriber, error)
	// GetSubscriptionHistoryByUserAndPeriod returns subscription history by user ID and
	// pricing plan period ID. Used for proration calculations and audit purposes.
	GetSubscriptionHistoryByUserAndPeriod(ctx context.Context, userID uint, periodID uint) (*models.SubscriptionHistory, error)
	// ListSubscribers returns a paginated list of subscribers with optional filtering
	ListSubscribers(ctx context.Context, filters []queryutil.CrudFilter, sorts []queryutil.Sort, pagination queryutil.Pagination) ([]Subscriber, int64, error)
	// GetRegistry returns the gateway registry for querying available gateways
	GetRegistry(ctx context.Context) GatewayRegistry
	// GetCheckoutUI returns checkout UI fragments for a plan
	GetCheckoutUI(ctx context.Context, userID uint, planID uint, gatewayType string, periodID uint) (*CheckoutUIResponse, error)
	// UpdateSubscriberPlan updates a subscriber's pricing plan period in the database
	// This is used for database-only plan changes when the gateway doesn't support backend plan changes
	UpdateSubscriberPlan(ctx context.Context, userID uint, gatewayType string, newPeriodID uint) (*PlanChangeResult, error)
}

// GatewayRegistry provides access to gateway information
type GatewayRegistry interface {
	GetAllGateways() *OrderedMap[string, GatewayIdentity]
}
