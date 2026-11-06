package order

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/platform/shopify"
	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/shared/apierror"
)

// The admin "Sync orders" action brings website orders in line with Shopify after they were
// changed there: a balance billed on the deposit order, a deposit order converted by hand, a
// refund. Only what Shopify owns is copied: the order total, its payment status and product
// titles. Quantities, cancellations and lines added in Shopify touch pre-order and
// fulfillment state the app keeps itself, so they are reported for an admin, never applied.

// OrderSyncStore loads and saves what the order sync changes. It is kept apart from Store so
// the Store test doubles do not have to grow.
type OrderSyncStore interface {
	ListOrdersForShopifySync(ctx context.Context) ([]Order, error)
	ApplyOrderShopifySync(ctx context.Context, orderID string, upd OrderSyncUpdate) error
}

// OrderSyncUpdate holds the fields a sync changes; nil and empty mean "leave as is".
type OrderSyncUpdate struct {
	TotalPrice      *float64
	FinancialStatus *string
	ItemTitles      map[string]string // order line item ID → title
}

func (u OrderSyncUpdate) isEmpty() bool {
	return u.TotalPrice == nil && u.FinancialStatus == nil && len(u.ItemTitles) == 0
}

type orderSyncPlan struct {
	Update   OrderSyncUpdate
	Changes  []string
	Warnings []string
}

// SetOrderReader enables the order sync with Shopify.
func (s *service) SetOrderReader(reader shopify.OrderReader) {
	s.orderReader = reader
}

func (s *service) SyncOrdersFromShopify(ctx context.Context) (*OrderSyncResultDTO, error) {
	store, ok := s.store.(OrderSyncStore)
	if s.orderReader == nil || !ok {
		return nil, apierror.New(http.StatusServiceUnavailable, "order_sync_unavailable", "Order sync with Shopify is not configured")
	}

	orders, err := store.ListOrdersForShopifySync(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "order sync: loading orders failed", "error", err)
		return nil, apierror.ErrInternal
	}
	ids := make([]string, 0, len(orders))
	for _, o := range orders {
		ids = append(ids, *o.ShopifyOrderID)
	}
	snaps, err := s.orderReader.GetOrdersForSync(ctx, ids)
	if err != nil {
		slog.ErrorContext(ctx, "order sync: reading Shopify orders failed", "error", err)
		return nil, apierror.New(http.StatusBadGateway, "shopify_sync_error", "Could not read orders from Shopify. Nothing was changed; try again.")
	}

	result := &OrderSyncResultDTO{Checked: len(orders), Orders: []OrderSyncEntryDTO{}}
	for i := range orders {
		o := &orders[i]
		entry := OrderSyncEntryDTO{OrderID: o.ID, OrderNumber: o.OrderNumber}

		snap := snaps[shopify.GIDNumericID(*o.ShopifyOrderID)]
		if snap == nil {
			result.Failed++
			entry.Warnings = []string{"Not found in Shopify."}
			result.Orders = append(result.Orders, entry)
			continue
		}
		if !isWebsiteOrderSnapshot(snap) {
			result.Skipped++
			continue
		}

		plan := planOrderSync(o, snap)
		entry.Changes, entry.Warnings = plan.Changes, plan.Warnings
		if !plan.Update.isEmpty() {
			if err := store.ApplyOrderShopifySync(ctx, o.ID, plan.Update); err != nil {
				slog.ErrorContext(ctx, "order sync: saving order failed", "order_id", o.ID, "error", err)
				result.Failed++
				entry.Changes = nil
				entry.Warnings = append(entry.Warnings, "Could not save the changes from Shopify.")
			} else {
				result.Updated++
			}
		}
		if len(entry.Changes) > 0 || len(entry.Warnings) > 0 {
			result.Orders = append(result.Orders, entry)
		}
	}
	return result, nil
}

func isWebsiteOrderSnapshot(snap *shopify.OrderSyncSnapshot) bool {
	for _, a := range snap.CustomAttributes {
		if a.Key == shopify.WholesaleSourceAttribute.Key && a.Value == shopify.WholesaleSourceAttribute.Value {
			return true
		}
	}
	return false
}

func syncLineAttr(line shopify.OrderSyncLine, key string) string {
	for _, a := range line.CustomAttributes {
		if a.Key == key {
			return a.Value
		}
	}
	return ""
}

func isSyncDepositLine(line shopify.OrderSyncLine) bool {
	return syncLineAttr(line, preorderDepositAttrType) == preorderDepositAttrValue
}

// syncLineVariant is the variant a line stands for: its own, or for a deposit line (a custom
// item) the variant it references.
func syncLineVariant(line shopify.OrderSyncLine) string {
	if line.VariantID != "" {
		return shopify.GIDNumericID(line.VariantID)
	}
	if isSyncDepositLine(line) {
		return shopify.GIDNumericID(syncLineAttr(line, preorderVariantRefAttr))
	}
	return ""
}

// planOrderSync works out what a sync changes on one order and what it only reports. It reads
// but never changes anything, so every rule is testable without Shopify.
func planOrderSync(o *Order, snap *shopify.OrderSyncSnapshot) orderSyncPlan {
	var plan orderSyncPlan

	if !moneyEqual(o.TotalPrice, snap.CurrentTotal) {
		total := round2(snap.CurrentTotal)
		plan.Update.TotalPrice = &total
		plan.Changes = append(plan.Changes, fmt.Sprintf("Total $%.2f → $%.2f", o.TotalPrice, total))
	}
	if status := strings.ToLower(strings.TrimSpace(snap.FinancialStatus)); status != "" && status != o.FinancialStatus {
		plan.Update.FinancialStatus = &status
		plan.Changes = append(plan.Changes, fmt.Sprintf("Payment status %s → %s", orderSyncStatusLabel(o.FinancialStatus), orderSyncStatusLabel(status)))
	}
	if snap.Cancelled {
		plan.Warnings = append(plan.Warnings, "Cancelled in Shopify but still open here. Cancel it in the app if that is right.")
	}

	// What Shopify holds per variant: product lines plus the deposit lines still standing in
	// for units whose balance was not billed on this order.
	shopifyUnits := make(map[string]int)
	productTitle := make(map[string]string)
	lineByID := make(map[string]shopify.OrderSyncLine)
	var variantOrder []string
	for _, line := range snap.LineItems {
		lineByID[shopify.GIDNumericID(line.ID)] = line
		if line.CurrentQuantity < 1 {
			continue
		}
		if syncLineAttr(line, "charge_type") == preorderShippingDepositChargeType {
			continue
		}
		variant := syncLineVariant(line)
		if variant == "" {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%q (×%d) is on the Shopify order but not in the app.", line.Title, line.CurrentQuantity))
			continue
		}
		if _, seen := shopifyUnits[variant]; !seen {
			variantOrder = append(variantOrder, variant)
		}
		shopifyUnits[variant] += line.CurrentQuantity
		if line.VariantID != "" && productTitle[variant] == "" {
			productTitle[variant] = line.Title
		}
	}

	appUnits := make(map[string]int)
	appTitle := make(map[string]string)
	for _, it := range o.Items {
		if it.ItemStatus == "cancelled" {
			continue
		}
		variant := shopify.GIDNumericID(it.ShopifyVariantID)
		appUnits[variant] += it.Quantity
		current := ""
		if it.Title != nil {
			current = *it.Title
		}
		if appTitle[variant] == "" {
			appTitle[variant] = current
		}

		title := syncedItemTitle(it, variant, lineByID, productTitle)
		if title == "" || title == current {
			continue
		}
		if plan.Update.ItemTitles == nil {
			plan.Update.ItemTitles = make(map[string]string)
		}
		plan.Update.ItemTitles[it.ID] = title
		plan.Changes = append(plan.Changes, fmt.Sprintf("%q → %q", current, title))
	}

	var appOnly []string
	for v := range appUnits {
		if _, inShopify := shopifyUnits[v]; !inShopify {
			appOnly = append(appOnly, v)
		}
	}
	sort.Strings(appOnly)
	for _, v := range append(variantOrder, appOnly...) {
		if shopifyUnits[v] == appUnits[v] {
			continue
		}
		name := productTitle[v]
		if name == "" {
			name = appTitle[v]
		}
		if appUnits[v] == 0 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%q (×%d) is on the Shopify order but not in the app.", name, shopifyUnits[v]))
			continue
		}
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("%q: %d in the app, %d in Shopify. Quantities are not synced; check the order.", name, appUnits[v], shopifyUnits[v]))
	}
	return plan
}

// syncedItemTitle is the title an item should show after the sync, or "" to leave it. A
// pre-order item keeps its deposit title until its deposit line is gone from the order, which
// happens once its balance is billed on the order and the real product line replaces it.
func syncedItemTitle(it OrderItem, variant string, lineByID map[string]shopify.OrderSyncLine, productTitle map[string]string) string {
	if it.Type != "pre_order" {
		if it.ShopifyLineItemID != nil {
			if line, ok := lineByID[shopify.GIDNumericID(*it.ShopifyLineItemID)]; ok && line.CurrentQuantity > 0 {
				return line.Title
			}
		}
		return productTitle[variant]
	}

	var deposits []shopify.OrderSyncLine
	if it.ShopifyLineItemID != nil {
		if line, ok := lineByID[shopify.GIDNumericID(*it.ShopifyLineItemID)]; ok && isSyncDepositLine(line) {
			deposits = append(deposits, line)
		}
	}
	if len(deposits) == 0 {
		for _, line := range lineByID {
			if isSyncDepositLine(line) && syncLineVariant(line) == variant {
				deposits = append(deposits, line)
			}
		}
	}
	if len(deposits) == 0 {
		return ""
	}
	for _, d := range deposits {
		if d.CurrentQuantity > 0 {
			return ""
		}
	}
	return productTitle[variant]
}

func orderSyncStatusLabel(status string) string {
	if status == "" {
		return "unknown"
	}
	return strings.ReplaceAll(status, "_", " ")
}
