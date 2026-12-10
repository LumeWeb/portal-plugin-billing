package billing

import (
	"context"
	"errors"
	"fmt"

	pluginCore "go.lumeweb.com/portal-plugin-billing/core"
)

// GetCheckoutUI validates and returns checkout UI fragments for a plan
// This orchestrates validation and delegates to the gateway for UI fragments
func (s *BillingServiceDefault) GetCheckoutUI(
	ctx context.Context,
	userID uint,
	planID uint,
	gatewayType string,
	periodID uint,
) (*pluginCore.CheckoutUIResponse, error) {
	if periodID == 0 {
		return nil, fmt.Errorf("periodID is required")
	}

	// 1. Validate subscription state
	sub, err := s.GetActiveSubscription(ctx, userID)
	if err == nil && sub != nil {
		return nil, ErrUserAlreadySubscribed
	}

	// 2. Validate plan availability
	plan, err := s.pricingService.GetPricingPlan(ctx, planID)
	if err != nil {
		return nil, fmt.Errorf("plan not found: %w", err)
	}
	if !plan.IsActive {
		return nil, fmt.Errorf("plan is not active")
	}
	if !plan.IsPublic {
		return nil, fmt.Errorf("plan is not publicly available")
	}

	// 3. Resolve the period within the requested plan. Checking the price on a
	// period fetched by ID alone would let a paid period bypass a free plan, or
	// reject a paid plan with a misleading free-plan error.
	periods, err := s.pricingService.GetPricingPlanPeriods(ctx, planID)
	if err != nil {
		return nil, fmt.Errorf("failed to load pricing periods: %w", err)
	}

	periodFound := false
	periodPriceUSD := 0.0
	planHasPaidPeriod := false
	for _, p := range periods {
		if p.PriceUSD > 0 {
			planHasPaidPeriod = true
		}
		if p.ID == periodID {
			periodFound = true
			periodPriceUSD = p.PriceUSD
		}
	}

	if !periodFound {
		if len(periods) == 0 {
			return nil, fmt.Errorf("no pricing periods configured for plan %d", planID)
		}
		if !planHasPaidPeriod {
			return nil, ErrFreePlanNoCheckout
		}
		return nil, fmt.Errorf("%w: pricing period %d not found for plan %d", ErrCheckoutPeriodNotInPlan, periodID, planID)
	}

	// 4. Reject free periods before any gateway is involved. The default quota
	// plan is already the free tier, and no gateway has a free-activation path.
	if periodPriceUSD <= 0 {
		return nil, ErrFreePlanNoCheckout
	}

	// 5. Resolve gateway type
	if gatewayType == "" {
		gatewayType = "stripe" // default for now - could be configurable
	}

	// 6. Get gateway
	gateway, err := s.GetGateway(ctx, gatewayType)
	if err != nil {
		return nil, fmt.Errorf("failed to get payment gateway: %w", err)
	}

	// 7. Get checkout UI from gateway
	checkoutProvider, err := pluginCore.AsCheckoutProvider(gateway)
	if err != nil {
		CheckoutUIErrors.WithLabelValues(gatewayType, "interface_not_implemented").Inc()
		return nil, fmt.Errorf("gateway %s does not implement CheckoutProvider", gatewayType)
	}
	return checkoutProvider.GetCheckoutUI(ctx, userID, planID, periodID)
}

// Predefined checkout errors
var (
	ErrUserAlreadySubscribed = fmt.Errorf("user already has an active subscription")
	// ErrFreePlanNoCheckout is returned for $0 pricing periods. The free tier
	// comes from the default quota plan and must never reach a payment gateway.
	ErrFreePlanNoCheckout = errors.New("the free plan is included by default and does not require checkout")
	// ErrCheckoutPeriodNotInPlan is returned when the requested period does not
	// belong to the requested plan.
	ErrCheckoutPeriodNotInPlan = errors.New("pricing period does not belong to plan")
)
