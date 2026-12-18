package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
	"go.lumeweb.com/portal-plugin-billing/internal"
	"go.lumeweb.com/portal-plugin-billing/internal/api/dto"
	"go.lumeweb.com/portal-plugin-billing/internal/config"
	"go.lumeweb.com/portal-plugin-billing/internal/db/models"
	billingEvent "go.lumeweb.com/portal-plugin-billing/internal/event"
	"go.lumeweb.com/portal-plugin-billing/internal/gateway"
	"go.lumeweb.com/portal-plugin-billing/internal/gateway/atlos"
	"go.lumeweb.com/portal-plugin-billing/internal/gateway/stripe"
	"go.lumeweb.com/portal-plugin-billing/internal/service/credit"
	"go.lumeweb.com/portal-plugin-billing/pkg/ledger"
	"go.lumeweb.com/portal-plugin-billing/pkg/subscription"
	quotaCore "go.lumeweb.com/portal-plugin-quota/core"
	"go.lumeweb.com/portal/core"
	"go.lumeweb.com/portal/db"
	"go.lumeweb.com/portal/event"
	"go.lumeweb.com/queryutil"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type BillingServiceDefault struct {
	*core.BaseComponent
	gateways       *gateway.Registry
	config         *config.ServiceConfig
	pricingService pluginCore.PricingService
	quota          quotaCore.QuotaService
	coreCtx        core.Context
}

func (s *BillingServiceDefault) GetConfig() (any, error) {
	return &config.ServiceConfig{}, nil
}

var _ pluginCore.BillingService = (*BillingServiceDefault)(nil)

// activeEntitlementQuery limits a subscriber query to rows that still grant
// paid access. An ended billing period keeps access through the standard grace
// period, and a missing end date means the subscription has no fixed expiry.
func activeEntitlementQuery(tx *gorm.DB, now time.Time) *gorm.DB {
	graceCutoff := now.Add(-subscription.GracePeriodDefault())
	return tx.Where("is_active = ?", true).
		Where("(billing_period_end IS NULL OR billing_period_end > ?)", graceCutoff)
}

// NewBillingService creates a new billing service with default registry
func NewBillingService() (core.Service, []core.ContextBuilderOption, error) {
	return NewBillingServiceWithRegistry(gateway.GetRegistry())
}

// NewBillingServiceWithRegistry creates a new billing service with custom registry
// Useful for testing
func NewBillingServiceWithRegistry(registry *gateway.Registry) (core.Service, []core.ContextBuilderOption, error) {
	if registry == nil {
		return nil, nil, fmt.Errorf("gateway registry is nil")
	}
	service := &BillingServiceDefault{
		gateways: registry,
	}

	return service, core.ContextOptions(
		core.ContextWithStartupFunc(func(ctx core.Context) error {
			event.OnBootStartupFuncsCompleted(ctx, func(c core.Context, ctx context.Context) error {
				return service.registerGateways(c, ctx)
			})

			return nil
		}),
	), nil
}

// gatewaySetupFunc is a function that sets up a gateway
type gatewaySetupFunc func() (string, pluginCore.GatewayIdentity, error)

// gatewaySetup holds the setup configuration for a gateway
type gatewaySetup struct {
	name string
	fn   gatewaySetupFunc
}

// registerGateways registers all configured payment gateways
func (s *BillingServiceDefault) registerGateways(c core.Context, ctx context.Context) error {
	s.config = core.GetServiceConfig[*config.ServiceConfig](c, pluginCore.BILLING_SERVICE)
	s.coreCtx = c

	s.pricingService = core.GetService[pluginCore.PricingService](c, pluginCore.PRICING_SERVICE)
	if s.pricingService == nil {
		return fmt.Errorf("pricing service is required but not available")
	}
	s.quota = core.GetService[quotaCore.QuotaService](c, quotaCore.QUOTA_SERVICE)

	opts := pluginCore.GatewaySetupOptions{
		Logger:     s.Logger(),
		Ctx:        c,
		Context:    ctx,
		BillingSvc: s,
		PricingSvc: s.pricingService,
		HTTP:       core.GetService[core.HTTPService](c, core.HTTP_SERVICE),
		Quota:      core.GetService[quotaCore.QuotaService](c, quotaCore.QUOTA_SERVICE),
		User:       core.GetService[core.UserService](c, core.USER_SERVICE),
		CreditSvc:  core.GetService[pluginCore.CreditService](c, pluginCore.CREDIT_SERVICE),
	}

	return s.setupGateways(ctx, opts)
}

func (s *BillingServiceDefault) setupGateways(ctx context.Context, opts pluginCore.GatewaySetupOptions) error {
	setups := s.getGatewaySetups(opts)

	for _, setup := range setups {
		msg, gw, err := setup.fn()
		if err != nil {
			return fmt.Errorf("failed to setup %s gateway: %w", setup.name, err)
		}
		if gw != nil {
			if err := s.gateways.Register(ctx, gw); err != nil {
				return fmt.Errorf("failed to register %s gateway: %w", setup.name, err)
			}

			// If the gateway implements MetricsProvider, register its metrics
			// with the plugin's prometheus registry automatically.
			if metricsProvider, ok := gw.(pluginCore.MetricsProvider); ok {
				if err := core.RegisterPluginMetrics(internal.PLUGIN_NAME, metricsProvider.Metrics()); err != nil {
					opts.Logger.Error("Failed to register gateway metrics",
						zap.String("gateway", setup.name),
						zap.Error(err))
				}
			}
		}
		if msg != "" {
			s.Logger().Info(msg)
		}
	}

	return nil
}

func (s *BillingServiceDefault) getGatewaySetups(opts pluginCore.GatewaySetupOptions) []gatewaySetup {
	return []gatewaySetup{
		{
			name: "stripe",
			fn: func() (string, pluginCore.GatewayIdentity, error) {
				return stripe.Setup(opts, s.config)
			},
		},
		{
			name: "atlos",
			fn: func() (string, pluginCore.GatewayIdentity, error) {
				return atlos.Setup(opts, s.config.Atlos)
			},
		},
	}
}

func (s *BillingServiceDefault) ID() string {
	return pluginCore.BILLING_SERVICE
}

func (s *BillingServiceDefault) GetSignatureHeader(ctx context.Context, gatewayType string) (string, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSignatureHeader")
	defer span.End()

	if s.gateways == nil {
		return "", fmt.Errorf("gateway registry not initialized")
	}
	return s.gateways.GetSignatureHeader(ctx, gatewayType)
}

func (s *BillingServiceDefault) RegisterGateway(ctx context.Context, gateway pluginCore.PaymentGateway) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.RegisterGateway")
	defer span.End()

	if s.gateways == nil {
		return fmt.Errorf("gateway registry not initialized")
	}
	return s.gateways.Register(ctx, gateway)
}

func (s *BillingServiceDefault) GetGateway(_ context.Context, gatewayType string) (pluginCore.GatewayIdentity, error) {
	if s.gateways == nil {
		return nil, fmt.Errorf("gateway registry not initialized")
	}
	_gateway, exists := s.gateways.Get(gatewayType)
	if !exists {
		return nil, pluginCore.ErrGatewayNotFound
	}
	return _gateway, nil
}

func (s *BillingServiceDefault) ProcessWebhook(ctx context.Context, gatewayType string, signature string, payload []byte) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.ProcessWebhook")
	defer span.End()

	if s.gateways == nil {
		return fmt.Errorf("gateway registry not initialized")
	}

	eventID, err := s.gateways.ExtractEventID(ctx, gatewayType, payload)
	if err != nil {
		return fmt.Errorf("failed to extract event ID: %w", err)
	}

	eventType, err := s.gateways.ExtractEventType(ctx, gatewayType, payload)
	if err != nil {
		return fmt.Errorf("failed to extract event type: %w", err)
	}

	return core.MetricTrack(
		WebhookDuration.WithLabelValues(gatewayType, eventType),
		WebhookProcessed.WithLabelValues(gatewayType, eventType, LabelStatusError),
		func() error {
			if err := s.gateways.ValidateWebhook(ctx, gatewayType, signature, payload); err != nil {
				return fmt.Errorf("webhook validation failed: %w", err)
			}

			claimed, claimErr := s.claimWebhookEvent(ctx, gatewayType, eventID, eventType, payload)
			if claimErr != nil {
				return fmt.Errorf("failed to claim webhook event: %w", claimErr)
			}
			if !claimed {
				s.Logger().Debug("webhook event already processed, skipping",
					zap.String("event_id", eventID),
					zap.String("gateway_type", gatewayType),
					zap.String("event_type", eventType))
				return nil
			}

			if err := s.gateways.HandleWebhook(ctx, gatewayType, payload); err != nil {
				if releaseErr := s.releaseWebhookEventClaim(ctx, gatewayType, eventID); releaseErr != nil {
					s.Logger().Error("failed to release webhook event claim",
						zap.Error(releaseErr),
						zap.String("event_id", eventID),
						zap.String("gateway_type", gatewayType))
				}
				return fmt.Errorf("failed to handle webhook: %w", err)
			}

			if err := s.markWebhookEventProcessed(ctx, gatewayType, eventID); err != nil {
				return fmt.Errorf("failed to mark webhook event as processed: %w", err)
			}

			return nil
		},
	)
}

func (s *BillingServiceDefault) claimWebhookEvent(ctx context.Context, gatewayType, eventID, eventType string, payload []byte) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.claimWebhookEvent")
	defer span.End()

	var claimed bool
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		evt := &models.WebhookEvent{
			GatewayType: gatewayType,
			EventID:     eventID,
			EventType:   eventType,
			Payload:     payload,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(evt)
		claimed = res.RowsAffected == 1
		return res
	})
	return claimed, err
}

func (s *BillingServiceDefault) markWebhookEventProcessed(ctx context.Context, gatewayType, eventID string) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.markWebhookEventProcessed")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&models.WebhookEvent{}).
			Where("gateway_type = ? AND event_id = ?", gatewayType, eventID).
			Updates(map[string]any{"processed_at": time.Now().UTC()})
	})
}

func (s *BillingServiceDefault) releaseWebhookEventClaim(ctx context.Context, gatewayType, eventID string) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.releaseWebhookEventClaim")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&models.WebhookEvent{}).
			Where("gateway_type = ? AND event_id = ?", gatewayType, eventID).
			Update("deleted_at", time.Now().UTC())
	})
}

func (s *BillingServiceDefault) CreateOrUpdateSubscriber(ctx context.Context, userID uint, gatewayType, externalID, subscriptionID string, isActive bool, pricingPlanPeriodID *uint, opts ...pluginCore.SubscriberOption) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.CreateOrUpdateSubscriber")
	defer span.End()

	// Apply subscriber options
	subOptions := pluginCore.ApplySubscriberOptions(opts...)

	// Tracks whether this call inserted a brand-new subscriber row (insert path
	// only) and the plan ID behind the validated period, so the created event
	// can be fired after the transaction commits.
	var createdNewSubscription bool
	var planID uint

	err := core.MetricTrack(
		nil,
		SubscriberCreated.WithLabelValues(gatewayType, LabelStatusError),
		func() error {
			// Validate pricing plan period if provided
			if pricingPlanPeriodID != nil {
				period, err := s.pricingService.GetPricingPlanPeriod(ctx, *pricingPlanPeriodID)
				if err != nil {
					return fmt.Errorf("failed to validate pricing plan period: %w", err)
				}
				if period == nil {
					return fmt.Errorf("pricing plan period with ID %d not found", *pricingPlanPeriodID)
				}
				planID = period.PricingPlanID
			}

			// Activation is monotonic: a pending-create (isActive=false) from
			// checkout.session.completed must NOT deactivate a subscription that
			// invoice.paid already activated. Webhook events arrive out of order,
			// so checkout may be processed AFTER the invoice. Only a true activate
			// (or an explicit Deactivate/Pause from a cancel/pause event) flips a
			// subscriber to inactive. This prevents the reverse-clobber under
			// reordering.
			activate := isActive

			// Prepare updates map. is_active is expressed with a CASE so it is
			// monotonic: it only ever flips inactive->active (never active->inactive)
			// on this create/update path. pricing_plan_period_id is only written when
			// this call carries a non-nil value, so a late pending write (nil period)
			// never regresses a plan already set on an active subscription.
			updates := map[string]any{
				"external_id":     externalID,
				"subscription_id": subscriptionID,
				"is_active":       gorm.Expr("CASE WHEN is_active = ? THEN ? ELSE ? END", true, true, activate),
				"deleted_at":      nil,
			}
			if pricingPlanPeriodID != nil {
				updates["pricing_plan_period_id"] = *pricingPlanPeriodID
			}
			if activate {
				updates["payment_status"] = pluginCore.PaymentStatusSucceeded
			}
			if subOptions.BillingPeriodStart != nil {
				updates["billing_period_start"] = *subOptions.BillingPeriodStart
			}
			if subOptions.BillingPeriodEnd != nil {
				updates["billing_period_end"] = *subOptions.BillingPeriodEnd
			}
			if subOptions.ClearWillCancelAt {
				updates["will_cancel_at"] = nil
			} else if subOptions.WillCancelAt != nil {
				updates["will_cancel_at"] = *subOptions.WillCancelAt
			}

			return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				if subscriptionID != "" {
					// A user has at most ONE active subscription per gateway. When
					// activating a (possibly new) subscription, first retire any other
					// active row for this user/gateway so the partial active index
					// (active_gateway_key) slot is free. This also handles plan changes
					// where the old subscription is superseded. Monotonic guard: only a
					// true activation retires peers; a pending write never does.
					if activate {
						retire := tx.Model(&models.Subscriber{}).
							Where("user_id = ? AND gateway_type = ? AND is_active = ? AND subscription_id <> ?",
								userID, gatewayType, true, subscriptionID).
							Updates(map[string]any{"is_active": false})
						if retire.Error != nil {
							return retire
						}
					}

					// One real subscription => one local row. The unique index on
					// subscription_id guarantees a concurrent writer cannot create a
					// second row.
					exact := tx.Unscoped().Model(&models.Subscriber{}).
						Where("user_id = ? AND gateway_type = ? AND subscription_id = ?",
							userID, gatewayType, subscriptionID).
						Updates(updates)
					if exact.Error != nil {
						return exact
					}
					if exact.RowsAffected > 0 {
						return exact
					}

					// No row with this subscription id yet. Adopt a pending row that
					// was created without a subscription id (e.g. ATLOS credit-only
					// pre-subscription state). Never clobber a row carrying a
					// different real subscription id.
					adopt := tx.Unscoped().Model(&models.Subscriber{}).
						Where("user_id = ? AND gateway_type = ? AND (subscription_id = '' OR subscription_id IS NULL)",
							userID, gatewayType).
						Updates(updates)
					if adopt.Error != nil {
						return adopt
					}
					if adopt.RowsAffected > 0 {
						return adopt
					}

					// Nothing to update - insert. ON CONFLICT makes it atomic: if a
					// concurrent writer inserted first, update that row rather than
					// creating a duplicate.
					sub := models.Subscriber{
						UserID:              userID,
						GatewayType:         gatewayType,
						ExternalID:          externalID,
						SubscriptionID:      subscriptionID,
						IsActive:            activate,
						PricingPlanPeriodID: pricingPlanPeriodID,
						BillingPeriodStart:  subOptions.BillingPeriodStart,
						BillingPeriodEnd:    subOptions.BillingPeriodEnd,
					}
					if !subOptions.ClearWillCancelAt && subOptions.WillCancelAt != nil {
						sub.WillCancelAt = subOptions.WillCancelAt
					}
					// The conflict update must be monotonic for is_active, the same
					// as the exact/adopt update paths. On MySQL, "ON CONFLICT
					// (user_id, gateway_type, sub_key)" degrades to ON DUPLICATE KEY
					// UPDATE, which fires on ANY unique index (including
					// active_gateway_key). Writing is_active raw from `activate`
					// would let a late pending write (isActive=false) deactivate a
					// row made active by a competing event. The CASE expression
					// keeps an already-active row active regardless of which unique
					// key the insert collides on.
					//
					// Ownership is NOT reassigned here: user_id and gateway_type are
					// part of the unique key and deliberately absent from the
					// assignments, so a cross-user collision can never hijack
					// another user's subscription row.
					now := time.Now().UTC()
					assignments := map[string]interface{}{
						"external_id":          externalID,
						"is_active":            gorm.Expr("CASE WHEN is_active = ? THEN ? ELSE ? END", true, true, activate),
						"billing_period_start": subOptions.BillingPeriodStart,
						"billing_period_end":   subOptions.BillingPeriodEnd,
						"deleted_at":           nil,
						"updated_at":           now,
					}
					if pricingPlanPeriodID != nil {
						assignments["pricing_plan_period_id"] = *pricingPlanPeriodID
					}
					if !subOptions.ClearWillCancelAt && subOptions.WillCancelAt != nil {
						assignments["will_cancel_at"] = subOptions.WillCancelAt
					} else if subOptions.ClearWillCancelAt {
						assignments["will_cancel_at"] = nil
					}
					createResult := tx.Clauses(clause.OnConflict{
						Columns: []clause.Column{
							{Name: "user_id"},
							{Name: "gateway_type"},
							{Name: "sub_key"},
						},
						DoUpdates: clause.Assignments(assignments),
					}).Create(&sub)
					if createResult.Error != nil {
						return createResult
					}
					// On MySQL the ON CONFLICT clause degrades to ON DUPLICATE KEY
					// UPDATE, which fires on ANY unique-index collision (including
					// active_gateway_key) and reports no error. RowsAffected is 1 only
					// for a true insert (2 for a conflict update), so gate the created
					// flag on it: a conflict that updated an existing row must not fire
					// a spurious "new subscription" event.
					createdNewSubscription = createResult.RowsAffected == 1
					return createResult
				}

				// Empty subscription id (ATLOS plan change before a subscription
				// exists): single row per (user, gateway).
				fallback := tx.Unscoped().Model(&models.Subscriber{}).
					Where("user_id = ? AND gateway_type = ?", userID, gatewayType).
					Updates(updates)
				if fallback.Error != nil {
					return fallback
				}
				if fallback.RowsAffected > 0 {
					return fallback
				}

				sub := models.Subscriber{
					UserID:              userID,
					GatewayType:         gatewayType,
					ExternalID:          externalID,
					IsActive:            activate,
					PricingPlanPeriodID: pricingPlanPeriodID,
					BillingPeriodStart:  subOptions.BillingPeriodStart,
					BillingPeriodEnd:    subOptions.BillingPeriodEnd,
				}
				if !subOptions.ClearWillCancelAt && subOptions.WillCancelAt != nil {
					sub.WillCancelAt = subOptions.WillCancelAt
				}
				return tx.Create(&sub)
			})
		},
	)
	if err != nil {
		return err
	}

	// Fire the created event only for a brand-new subscription row (insert path).
	// Update/adopt paths deliberately do not fire, so listeners see one event per
	// real subscription. A concurrent duplicate webhook for the same subscription
	// may rarely reach the insert branch twice and fire twice; that is acceptable
	// for notifications and keeps this path free of extra queries.
	if createdNewSubscription && subscriptionID != "" && s.coreCtx != nil {
		periodID := uint(0)
		if pricingPlanPeriodID != nil {
			periodID = *pricingPlanPeriodID
		}
		evt := billingEvent.NewSubscriptionCreatedEvent(ctx, userID, subscriptionID, gatewayType, planID, periodID)
		if fireErr := core.Fire(s.coreCtx, billingEvent.EVENT_SUBSCRIPTION_CREATED, evt); fireErr != nil {
			s.Logger().Error("failed to fire subscription created event",
				zap.Uint("user_id", userID),
				zap.String("subscription_id", subscriptionID),
				zap.Error(fireErr))
		}
	}
	return nil
}

// DeactivateSubscriber deactivates a subscriber. Quota reset failures are
// logged but not returned, so webhook retries and plan-change flows that will
// assign a new quota plan immediately are not interrupted.
func (s *BillingServiceDefault) DeactivateSubscriber(ctx context.Context, userID uint, gatewayType string) error {
	_, err := s.deactivateSubscriber(ctx, gatewayType,
		"user_id = ? AND gateway_type = ?", []any{userID, gatewayType}, false, false)
	return err
}

// DeactivateSubscriberStrict deactivates a subscriber and returns any quota
// reset failure. Callers that cannot rely on a retry or a follow-up plan
// assignment should use this variant so the failure is visible.
func (s *BillingServiceDefault) DeactivateSubscriberStrict(ctx context.Context, userID uint, gatewayType string) error {
	_, err := s.deactivateSubscriber(ctx, gatewayType,
		"user_id = ? AND gateway_type = ?", []any{userID, gatewayType}, true, false)
	return err
}

// DeactivateExpiredSubscriber deactivates a subscriber only when it is still
// active and its billing period has remained expired past the grace cutoff.
// The conditional update makes a renewal or checkout that completed after the
// expiration batch was read a no-op instead of wiping the refreshed period.
func (s *BillingServiceDefault) DeactivateExpiredSubscriber(ctx context.Context, subscriberID uint, gatewayType string, now time.Time) (bool, error) {
	graceCutoff := now.Add(-subscription.GracePeriodDefault())
	return s.deactivateSubscriber(ctx, gatewayType,
		"id = ? AND gateway_type = ? AND is_active = ? AND billing_period_end IS NOT NULL AND billing_period_end <= ?",
		[]any{subscriberID, gatewayType, true, graceCutoff}, false, true)
}

// DeactivateSubscriberByID deactivates exactly one subscriber row. Used by
// reconcilers that must not touch a newer subscription for the same user.
func (s *BillingServiceDefault) DeactivateSubscriberByID(ctx context.Context, subscriberID uint, gatewayType string) error {
	_, err := s.deactivateSubscriber(ctx, gatewayType,
		"id = ? AND gateway_type = ?", []any{subscriberID, gatewayType}, false, false)
	return err
}

func (s *BillingServiceDefault) deactivateSubscriber(ctx context.Context, gatewayType, baseWhere string, baseArgs []any, strictQuotaReset, requireQuotaReset bool) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.DeactivateSubscriber")
	defer span.End()

	var deactivated bool
	err := core.MetricTrack(
		nil,
		SubscriberDeactivated.WithLabelValues(gatewayType, LabelStatusError),
		func() error {
			var deactivatedPaidSubscription bool
			var userID uint
			var deactivatedSubscriber models.Subscriber
			var deactivatedHistoryID uint
			err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				deactivated = false
				deactivatedPaidSubscription = false
				deactivatedSubscriber = models.Subscriber{}
				deactivatedHistoryID = 0
				userID = 0

				// Get the current subscriber before deactivating to save to history.
				var subscriber models.Subscriber
				err := tx.Where(baseWhere, baseArgs...).
					Preload("PricingPlanPeriod").
					First(&subscriber).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					tx.Error = err
					return tx
				}
				if err == nil {
					userID = subscriber.UserID

					// Prefer the paid row for history when several rows share the
					// user/gateway pair. The row is still intact at this point.
					var historySubscriber models.Subscriber
					if paidErr := tx.Where(baseWhere, baseArgs...).
						Where("pricing_plan_period_id IS NOT NULL").
						Preload("PricingPlanPeriod").
						First(&historySubscriber).Error; paidErr == nil {
						subscriber = historySubscriber
					}
				}

				// Deactivate paid entitlement rows first. RowsAffected is the
				// authoritative signal that this call actually removed a paid
				// period, including for the conditional expiration update.
				paidUpdate := tx.WithContext(ctx).
					Model(&models.Subscriber{}).
					Where(baseWhere, baseArgs...).
					Where("pricing_plan_period_id IS NOT NULL").
					Updates(map[string]any{
						"is_active":              false,
						"pricing_plan_period_id": nil,
						"paused_at":              nil,
						"will_cancel_at":         nil,
					})
				if paidUpdate.Error != nil {
					tx.Error = paidUpdate.Error
					return tx
				}
				deactivatedPaidSubscription = paidUpdate.RowsAffected > 0

				// Clear any remaining matching rows that had no paid period.
				remaining := tx.WithContext(ctx).
					Model(&models.Subscriber{}).
					Where(baseWhere, baseArgs...).
					Where("pricing_plan_period_id IS NULL").
					Updates(map[string]any{
						"is_active":      false,
						"paused_at":      nil,
						"will_cancel_at": nil,
					})
				if remaining.Error != nil {
					tx.Error = remaining.Error
					return tx
				}
				deactivated = deactivatedPaidSubscription || remaining.RowsAffected > 0

				// Record history only when a paid row was actually removed by
				// this call. A stale expiration snapshot whose period was renewed
				// must not write an ended-history entry.
				if deactivatedPaidSubscription {
					deactivatedSubscriber = subscriber
				}
				if deactivatedPaidSubscription && subscriber.PricingPlanPeriodID != nil && subscriber.PricingPlanPeriod != nil {
					history := models.SubscriptionHistory{
						UserID:              subscriber.UserID,
						PricingPlanID:       subscriber.PricingPlanPeriod.PricingPlanID,
						PricingPlanPeriodID: *subscriber.PricingPlanPeriodID,
						PaymentGatewayType:  subscriber.GatewayType,
						BillingPeriodStart:  subscriber.BillingPeriodStart,
						BillingPeriodEnd:    subscriber.BillingPeriodEnd,
						StartedAt:           subscriber.CreatedAt,
						EndedAt:             time.Now().UTC(),
					}
					if err := tx.Create(&history).Error; err != nil {
						tx.Error = err
						return tx
					}
					deactivatedHistoryID = history.ID
				}

				return tx
			})
			if err != nil {
				return err
			}

			// Ending a subscription removes the paid entitlement. Reset to the
			// default quota plan so the old paid limits do not survive
			// cancellation, expiry, or an admin database cancel. Only reset when
			// the user has no remaining active subscription, since the quota plan
			// is per user while deactivation is per gateway.
			if deactivatedPaidSubscription && userID != 0 {
				if requireQuotaReset && s.quota == nil {
					if restoreErr := s.restoreDeactivatedSubscriber(ctx, deactivatedSubscriber, deactivatedHistoryID); restoreErr != nil {
						return fmt.Errorf("quota service not configured; restore failed: %w", restoreErr)
					}
					return fmt.Errorf("quota service not configured; cannot reset quota for user %d", userID)
				}

				if s.quota != nil {
					active, activeErr := s.IsUserActiveSubscriber(ctx, userID)
					if activeErr != nil {
						if requireQuotaReset {
							if restoreErr := s.restoreDeactivatedSubscriber(ctx, deactivatedSubscriber, deactivatedHistoryID); restoreErr != nil {
								return fmt.Errorf("failed to check remaining active subscriptions: %w; restore failed: %w", activeErr, restoreErr)
							}
							return fmt.Errorf("failed to check remaining active subscriptions after subscriber deactivation: %w", activeErr)
						}
						s.Logger().Error("failed to check for remaining active subscriptions after subscriber deactivation",
							zap.Uint("user_id", userID),
							zap.String("gateway_type", gatewayType),
							zap.Error(activeErr))
						if strictQuotaReset {
							return fmt.Errorf("%w: failed to check remaining active subscriptions: %w", pluginCore.ErrDeactivationQuotaReset, activeErr)
						}
						return nil
					}
					if !active {
						if err := s.quota.ResetUserQuotaPlan(ctx, userID); err != nil {
							if requireQuotaReset {
								if restoreErr := s.restoreDeactivatedSubscriber(ctx, deactivatedSubscriber, deactivatedHistoryID); restoreErr != nil {
									return fmt.Errorf("failed to reset quota plan: %w; restore failed: %w", err, restoreErr)
								}
								return fmt.Errorf("failed to reset quota plan after subscriber deactivation: %w", err)
							}
							s.Logger().Error("failed to reset quota plan after subscriber deactivation",
								zap.Uint("user_id", userID),
								zap.String("gateway_type", gatewayType),
								zap.Error(err))
							if strictQuotaReset {
								return fmt.Errorf("%w: %w", pluginCore.ErrDeactivationQuotaReset, err)
							}
						}
					}
				}
			}

			return nil
		},
	)
	return deactivated && err == nil, err
}

// restoreDeactivatedSubscriber compensates a required quota reset that failed
// after the deactivation committed. The conditional update only restores the
// same row if it is still in the deactivated state, so a concurrent renewal or
// checkout is never clobbered.
func (s *BillingServiceDefault) restoreDeactivatedSubscriber(ctx context.Context, subscriber models.Subscriber, historyID uint) error {
	if subscriber.ID == 0 {
		return nil
	}

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		updates := map[string]any{
			"is_active":              true,
			"pricing_plan_period_id": subscriber.PricingPlanPeriodID,
			"paused_at":              subscriber.PausedAt,
			"will_cancel_at":         subscriber.WillCancelAt,
		}
		if subscriber.BillingPeriodStart != nil {
			updates["billing_period_start"] = *subscriber.BillingPeriodStart
		}
		if subscriber.BillingPeriodEnd != nil {
			updates["billing_period_end"] = *subscriber.BillingPeriodEnd
		}

		restore := tx.Model(&models.Subscriber{}).
			Where("id = ? AND is_active = ? AND pricing_plan_period_id IS NULL", subscriber.ID, false).
			Updates(updates)
		if restore.Error != nil {
			return restore
		}
		if restore.RowsAffected > 0 && historyID != 0 {
			if err := tx.Delete(&models.SubscriptionHistory{}, historyID).Error; err != nil {
				tx.Error = err
				return tx
			}
		}
		return tx
	})
}

// MarkSubscriberPastDue records that a billing period ended without a renewal
// while leaving access enabled for the grace period.
func (s *BillingServiceDefault) MarkSubscriberPastDue(ctx context.Context, userID uint, gatewayType string) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.MarkSubscriberPastDue")
	defer span.End()

	return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&models.Subscriber{}).
			Where("user_id = ? AND gateway_type = ? AND is_active = ? AND payment_status <> ?",
				userID, gatewayType, true, pluginCore.PaymentStatusPastDue).
			Update("payment_status", pluginCore.PaymentStatusPastDue)
	})
}

func (s *BillingServiceDefault) PauseSubscriber(ctx context.Context, userID uint, gatewayType string) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.PauseSubscriber")
	defer span.End()

	return core.MetricTrack(
		nil,
		SubscriberDeactivated.WithLabelValues(gatewayType, LabelStatusError),
		func() error {
			now := time.Now().UTC()
			return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Model(&models.Subscriber{}).
					Where("user_id = ? AND gateway_type = ?", userID, gatewayType).
					Updates(map[string]any{"is_active": false, "paused_at": now})
			})
		},
	)
}

func (s *BillingServiceDefault) ResumeSubscriber(ctx context.Context, userID uint, gatewayType string) error {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.ResumeSubscriber")
	defer span.End()

	return core.MetricTrack(
		nil,
		SubscriberCreated.WithLabelValues(gatewayType, LabelStatusError),
		func() error {
			return db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
				return tx.Model(&models.Subscriber{}).
					Where("user_id = ? AND gateway_type = ?", userID, gatewayType).
					Updates(map[string]any{"is_active": true, "paused_at": nil})
			})
		},
	)
}

func (s *BillingServiceDefault) GetActiveSubscriber(ctx context.Context, userID uint, gatewayType string) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetActiveSubscriber")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return activeEntitlementQuery(tx.Preload("PricingPlanPeriod"), time.Now().UTC()).
			Where("user_id = ? AND gateway_type = ?", userID, gatewayType).
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &subscriber, nil
}

func (s *BillingServiceDefault) GetSubscriberByExternalID(ctx context.Context, externalID, gatewayType string) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSubscriberByExternalID")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("external_id = ? AND gateway_type = ?", externalID, gatewayType).
			Order("updated_at DESC").
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &subscriber, nil
}

func (s *BillingServiceDefault) GetSubscriberBySubscriptionID(ctx context.Context, subscriptionID, gatewayType string) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSubscriberBySubscriptionID")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("subscription_id = ? AND gateway_type = ?", subscriptionID, gatewayType).
			Order("updated_at DESC").
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &subscriber, nil
}

func (s *BillingServiceDefault) IsUserActiveSubscriber(ctx context.Context, userID uint) (bool, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.IsUserActiveSubscriber")
	defer span.End()

	var count int64
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return activeEntitlementQuery(tx.WithContext(ctx).Model(&models.Subscriber{}), time.Now().UTC()).
			Where("user_id = ? AND pricing_plan_period_id IS NOT NULL AND paused_at IS NULL", userID).
			Count(&count)
	})
	return count > 0, err
}

func (s *BillingServiceDefault) GetActiveSubscribersByGateway(ctx context.Context, gatewayType string) ([]pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetActiveSubscribersByGateway")
	defer span.End()

	var subscribers []models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return activeEntitlementQuery(tx.Preload("PricingPlanPeriod"), time.Now().UTC()).
			Where("gateway_type = ?", gatewayType).
			Find(&subscribers)
	})
	if err != nil {
		return nil, err
	}

	result := lo.Map(subscribers, func(sub models.Subscriber, _ int) pluginCore.Subscriber {
		return sub
	})
	return result, nil
}

func (s *BillingServiceDefault) GetExpiredSubscriptions(ctx context.Context, now time.Time, afterID uint, limit int) ([]pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetExpiredSubscriptions")
	defer span.End()

	if limit <= 0 {
		limit = 100
	}
	var subscribers []models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.WithContext(ctx).
			Preload("PricingPlanPeriod").
			Where("is_active = ? AND billing_period_end IS NOT NULL AND billing_period_end < ?", true, now).
			// Past-due rows remain candidates so a top-up during grace can be
			// retried on the next sweep. Marking is idempotent.
			Where("id > ?", afterID).
			Order("id ASC").
			Limit(limit).
			Find(&subscribers)
	})
	if err != nil {
		return nil, err
	}

	result := lo.Map(subscribers, func(sub models.Subscriber, _ int) pluginCore.Subscriber {
		return sub
	})
	return result, nil
}

// RenewSubscriptionFromBalance extends an expired subscription by one billing
// period using the user's ledger balance. The subscriber update and ledger debit
// share one transaction, and the update is conditional on the old period end so
// duplicate job runs or a concurrent webhook renewal cannot debit twice.
func (s *BillingServiceDefault) RenewSubscriptionFromBalance(ctx context.Context, subscriberID uint, now time.Time) (*pluginCore.SubscriptionRenewalResult, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.RenewSubscriptionFromBalance")
	defer span.End()

	var result pluginCore.SubscriptionRenewalResult

	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		result = pluginCore.SubscriptionRenewalResult{
			Status: pluginCore.SubscriptionRenewalStatusNotDue,
		}

		var subscriber models.Subscriber
		if err := tx.Preload("PricingPlanPeriod").First(&subscriber, subscriberID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return tx
			}
			tx.Error = err
			return tx
		}

		result.UserID = subscriber.UserID
		result.GatewayType = subscriber.GatewayType
		result.SubscriptionID = subscriber.SubscriptionID
		result.BillingPeriodStart = subscriber.BillingPeriodStart
		result.BillingPeriodEnd = subscriber.BillingPeriodEnd

		if !subscriber.IsActive || subscriber.BillingPeriodEnd == nil ||
			!subscriber.BillingPeriodEnd.Before(now) {
			return tx
		}
		if subscriber.WillCancelAt != nil {
			result.Status = pluginCore.SubscriptionRenewalStatusNotRenewable
			return tx
		}
		if subscriber.SubscriptionID != "" || subscriber.ExternalID != "" {
			result.Status = pluginCore.SubscriptionRenewalStatusNotRenewable
			return tx
		}
		if subscriber.PricingPlanPeriodID == nil || subscriber.PricingPlanPeriod == nil {
			result.Status = pluginCore.SubscriptionRenewalStatusNotRenewable
			return tx
		}

		period := subscriber.PricingPlanPeriod
		price := decimal.NewFromFloat(period.PriceUSD)
		result.PlanID = period.PricingPlanID
		result.PeriodID = period.ID
		result.QuotaPlanID = period.QuotaPlanID
		result.Amount = price

		if !price.GreaterThan(decimal.Zero) {
			result.Status = pluginCore.SubscriptionRenewalStatusNotRenewable
			return tx
		}
		if err := ledger.GetGlobalRegistry().ValidateAmount(pluginCore.TransactionTypeTime, price); err != nil {
			result.Status = pluginCore.SubscriptionRenewalStatusNotRenewable
			return tx
		}

		newStart := now.UTC()
		newEnd, err := subscription.CalculatePeriodEnd(
			newStart,
			subscription.Cadence(period.Cadence),
			period.RollingDays,
		)
		if err != nil {
			tx.Error = fmt.Errorf("failed to calculate renewal period: %w", err)
			return tx
		}

		creditRepo := credit.NewCreditRepository(tx)
		creditLedger := ledger.NewLedger(creditRepo, ledger.GetGlobalRegistry())
		balance, err := creditLedger.GetUserBalance(ctx, uint64(subscriber.UserID))
		if err != nil {
			tx.Error = fmt.Errorf("failed to get user balance: %w", err)
			return tx
		}
		if balance.LessThan(price) {
			result.Status = pluginCore.SubscriptionRenewalStatusInsufficientFunds
			return tx
		}

		oldEnd := *subscriber.BillingPeriodEnd
		update := tx.Model(&models.Subscriber{}).
			Where("id = ? AND is_active = ? AND will_cancel_at IS NULL AND billing_period_end = ? AND pricing_plan_period_id = ?",
				subscriber.ID, true, oldEnd, *subscriber.PricingPlanPeriodID).
			Updates(map[string]any{
				"billing_period_start": newStart,
				"billing_period_end":   newEnd,
				"payment_status":       "succeeded",
			})
		if update.Error != nil {
			return update
		}
		if update.RowsAffected == 0 {
			// Another process renewed or changed the subscription first.
			result.Status = pluginCore.SubscriptionRenewalStatusNotDue
			return tx
		}

		referenceID := fmt.Sprintf("subscription-renewal:%d:%d", subscriber.ID, oldEnd.UnixNano())
		metadata := ledger.CreditMetadata{
			Description: fmt.Sprintf("Prepaid renewal for subscription %d", subscriber.ID),
			CreatedBy:   0,
			Raw: map[string]interface{}{
				"subscriber_id":     subscriber.ID,
				"user_id":           subscriber.UserID,
				"pricing_plan_id":   period.PricingPlanID,
				"pricing_period_id": period.ID,
				"previous_end":      oldEnd.UTC().Format(time.RFC3339Nano),
				"new_end":           newEnd.UTC().Format(time.RFC3339Nano),
			},
		}
		if err := creditLedger.DebitCreditWithIdempotency(
			ctx,
			uint64(subscriber.UserID),
			price,
			pluginCore.TransactionTypeTime,
			referenceID,
			pluginCore.ReferenceTypeSubscriptionRenewal,
			referenceID,
			metadata,
		); err != nil {
			tx.Error = fmt.Errorf("failed to debit renewal: %w", err)
			return tx
		}

		result.Status = pluginCore.SubscriptionRenewalStatusRenewed
		result.BillingPeriodStart = &newStart
		result.BillingPeriodEnd = &newEnd
		return tx
	})
	if err != nil {
		return nil, err
	}

	if result.Status == pluginCore.SubscriptionRenewalStatusRenewed {
		// Renewing the same period must not downgrade a user whose period has
		// no quota plan (unlimited tier or an out-of-band assignment). This
		// matches the Stripe and ATLOS renewal paths.
		if s.quota != nil && result.QuotaPlanID != 0 {
			if quotaErr := s.quota.AssignUserToPlan(ctx, result.UserID, result.QuotaPlanID); quotaErr != nil {
				s.Logger().Error("failed to assign quota plan after prepaid renewal",
					zap.Uint("user_id", result.UserID),
					zap.Uint("quota_plan_id", result.QuotaPlanID),
					zap.Error(quotaErr))
			}
		}

		if s.coreCtx != nil {
			evt := billingEvent.NewSubscriptionActiveEvent(
				ctx,
				result.UserID,
				result.SubscriptionID,
				result.GatewayType,
				result.PlanID,
				result.PeriodID,
			)
			if err := core.Fire(s.coreCtx, billingEvent.EVENT_SUBSCRIPTION_ACTIVE, evt); err != nil {
				s.Logger().Error("failed to fire subscription active event after prepaid renewal",
					zap.Uint("user_id", result.UserID),
					zap.Error(err))
			}
		}
	}

	return &result, nil
}

func (s *BillingServiceDefault) GetActiveSubscription(ctx context.Context, userID uint) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetActiveSubscription")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return activeEntitlementQuery(tx.Preload("PricingPlanPeriod"), time.Now().UTC()).
			Where("user_id = ?", userID).
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &subscriber, nil
}

func (s *BillingServiceDefault) GetPausedSubscription(ctx context.Context, userID uint) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetPausedSubscription")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Preload("PricingPlanPeriod").
			Where("user_id = ? AND is_active = ? AND paused_at IS NOT NULL AND cancelled_at IS NULL", userID, false).
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &subscriber, nil
}

func (s *BillingServiceDefault) GetRegistry(ctx context.Context) pluginCore.GatewayRegistry {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetRegistry")
	defer span.End()

	return s.gateways
}

func (s *BillingServiceDefault) GetPendingCancellations(ctx context.Context, gatewayType string, now time.Time) ([]pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetPendingCancellations")
	defer span.End()

	var subscribers []models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.WithContext(ctx).
			Preload("PricingPlanPeriod").
			Where("gateway_type = ? AND will_cancel_at IS NOT NULL AND will_cancel_at <= ?", gatewayType, now).
			Find(&subscribers)
	})
	if err != nil {
		return nil, err
	}

	result := lo.Map(subscribers, func(sub models.Subscriber, _ int) pluginCore.Subscriber {
		return sub
	})
	return result, nil
}

func (s *BillingServiceDefault) GetSubscriberByID(ctx context.Context, id uint) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSubscriberByID")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Preload("PricingPlanPeriod").First(&subscriber, id)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}

	result := subscriber
	return &result, nil
}

func (s *BillingServiceDefault) GetSubscribersByUserID(ctx context.Context, userID uint) ([]pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSubscribersByUserID")
	defer span.End()

	var subscribers []models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Preload("PricingPlanPeriod").Where("user_id = ?", userID).Find(&subscribers)
	})
	if err != nil {
		return nil, err
	}

	result := lo.Map(subscribers, func(sub models.Subscriber, _ int) pluginCore.Subscriber {
		return sub
	})
	return result, nil
}

func (s *BillingServiceDefault) GetSubscriberByUserAndPeriod(ctx context.Context, userID uint, periodID uint) (*pluginCore.Subscriber, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSubscriberByUserAndPeriod")
	defer span.End()

	var subscriber models.Subscriber
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Preload("PricingPlanPeriod").
			Where("user_id = ? AND pricing_plan_period_id = ?", userID, periodID).
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}

	result := subscriber
	return &result, nil
}

func (s *BillingServiceDefault) GetSubscriptionHistoryByUserAndPeriod(ctx context.Context, userID uint, periodID uint) (*models.SubscriptionHistory, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.GetSubscriptionHistoryByUserAndPeriod")
	defer span.End()

	var history models.SubscriptionHistory
	err := db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Where("user_id = ? AND pricing_plan_period_id = ?", userID, periodID).
			Order("ended_at DESC").
			First(&history)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}

	return &history, nil
}

func (s *BillingServiceDefault) ListSubscribers(ctx context.Context, filters []queryutil.CrudFilter, sorts []queryutil.Sort, pagination queryutil.Pagination) ([]pluginCore.Subscriber, int64, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.ListSubscribers")
	defer span.End()

	filters, err := dto.SubscriberQueryPolicy().Normalize(filters, sorts)
	if err != nil {
		return nil, 0, err
	}
	var subscribers []models.Subscriber
	var total int64

	err = db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		query := tx.Model(&models.Subscriber{})

		// Apply filters using queryutil helper
		query = queryutil.ApplyFilters(query, filters, nil)

		// Get total count
		if err := query.Count(&total).Error; err != nil {
			return query
		}

		// Apply sorts using queryutil helper
		query = queryutil.ApplySort(query, sorts)

		// Apply pagination using queryutil helper
		query = queryutil.ApplyPagination(query, pagination)

		return query.Preload("PricingPlanPeriod").Find(&subscribers)
	})
	if err != nil {
		return nil, 0, err
	}

	result := lo.Map(subscribers, func(sub models.Subscriber, _ int) pluginCore.Subscriber {
		return sub
	})
	return result, total, nil
}

// UpdateSubscriberPlan updates a subscriber's pricing plan period in the database
// This is used for database-only plan changes when the gateway doesn't support backend plan changes
func (s *BillingServiceDefault) UpdateSubscriberPlan(ctx context.Context, userID uint, gatewayType string, newPeriodID uint) (*pluginCore.PlanChangeResult, error) {
	ctx, span := core.TraceMethod(ctx, "BillingServiceDefault.UpdateSubscriberPlan")
	defer span.End()

	// Get the new pricing plan period to verify it exists and get plan info
	newPeriod, err := s.pricingService.GetPricingPlanPeriod(ctx, newPeriodID)
	if err != nil {
		return nil, fmt.Errorf("failed to get new pricing plan period: %w", err)
	}
	if newPeriod == nil {
		return nil, fmt.Errorf("pricing plan period not found: %d", newPeriodID)
	}

	// Get the pricing plan to validate it's active
	plan, err := s.pricingService.GetPricingPlan(ctx, newPeriod.PricingPlanID)
	if err != nil {
		return nil, fmt.Errorf("failed to get pricing plan: %w", err)
	}
	if plan == nil || !plan.IsActive {
		return nil, fmt.Errorf("new plan is not active")
	}

	// Find the active subscriber for this user and gateway
	var subscriber models.Subscriber
	err = db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return activeEntitlementQuery(tx, time.Now().UTC()).
			Where("user_id = ? AND gateway_type = ?", userID, gatewayType).
			First(&subscriber)
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("no active subscription found for user %d", userID)
		}
		return nil, fmt.Errorf("failed to find active subscriber: %w", err)
	}

	// Store the old period ID for the result
	oldPeriodID := uint(0)
	if subscriber.PricingPlanPeriodID != nil {
		oldPeriodID = *subscriber.PricingPlanPeriodID
	}

	// Update the subscriber's pricing plan period
	now := time.Now()
	err = db.RetryableComponentTransaction(s, ctx, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&subscriber).Updates(map[string]any{
			"pricing_plan_period_id": newPeriodID,
			"previous_plan_id":       oldPeriodID,
			"updated_at":             now,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("failed to update subscriber plan: %w", err)
	}

	// Build the result
	result := &pluginCore.PlanChangeResult{
		Action:        pluginCore.PlanChangeActionComplete,
		EffectiveDate: &now,
	}

	return result, nil
}
