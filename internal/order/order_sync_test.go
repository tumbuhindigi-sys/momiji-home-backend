package order

import (
	"strings"
	"testing"

	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/platform/shopify"
)

const (
	basketVariant = "gid://shopify/ProductVariant/40113115562069"
	toteSyncVar   = "gid://shopify/ProductVariant/700"
)

func syncDepositLine(id string, current int) shopify.OrderSyncLine {
	return shopify.OrderSyncLine{
		ID:              id,
		Title:           "[PREORDER] Strawberry Wicker Rattan Basket (Deposit 50%)",
		Quantity:        6,
		CurrentQuantity: current,
		CustomAttributes: []shopify.AttributeInput{
			{Key: "type", Value: "preorder_dp"},
			{Key: "variant_ref", Value: basketVariant},
		},
	}
}

func syncProductLine(id, variant, title string, current int) shopify.OrderSyncLine {
	return shopify.OrderSyncLine{ID: id, Title: title, VariantID: variant, Quantity: current, CurrentQuantity: current}
}

// #4308: a basket pre-order and a tote, paid $387.38 at checkout.
func syncOrder4308() *Order {
	return &Order{
		ID:              "order-4308",
		OrderNumber:     "ORD-4308",
		TotalPrice:      387.38,
		FinancialStatus: "paid",
		Items: []OrderItem{
			{ID: "item-basket", ShopifyVariantID: basketVariant, Type: "pre_order", Quantity: 6,
				Title: strPtr("[PREORDER] Strawberry Wicker Rattan Basket (Deposit 50%)")},
			{ID: "item-tote", ShopifyVariantID: toteSyncVar, Type: "ship_ready", Quantity: 1,
				Title: strPtr("Amy Dollhouse Tote"), ShopifyLineItemID: strPtr("gid://shopify/LineItem/2")},
		},
	}
}

func wholesaleSnapshot(total float64, status string, lines ...shopify.OrderSyncLine) *shopify.OrderSyncSnapshot {
	return &shopify.OrderSyncSnapshot{
		ID:               "4308",
		FinancialStatus:  status,
		CurrentTotal:     total,
		CustomAttributes: []shopify.AttributeInput{shopify.WholesaleSourceAttribute},
		LineItems:        lines,
	}
}

func TestPlanOrderSync_UnchangedOrderChangesNothing(t *testing.T) {
	snap := wholesaleSnapshot(387.38, "PAID",
		syncDepositLine("gid://shopify/LineItem/1", 6),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 1),
	)

	plan := planOrderSync(syncOrder4308(), snap)

	if !plan.Update.isEmpty() || len(plan.Changes) > 0 || len(plan.Warnings) > 0 {
		t.Fatalf("expected no changes, got %+v", plan)
	}
}

// The deposit line was taken to 0 and the real basket added at full price, as a balance edit
// does; the balance is still unpaid.
func TestPlanOrderSync_ConvertedDepositOrderTakesTheProductTitleAndTotal(t *testing.T) {
	snap := wholesaleSnapshot(694.50, "PARTIALLY_PAID",
		syncDepositLine("gid://shopify/LineItem/1", 0),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 1),
		syncProductLine("gid://shopify/LineItem/3", basketVariant, "Strawberry Wicker Rattan Basket", 6),
	)

	plan := planOrderSync(syncOrder4308(), snap)

	if plan.Update.TotalPrice == nil || *plan.Update.TotalPrice != 694.50 {
		t.Fatalf("expected total 694.50, got %v", plan.Update.TotalPrice)
	}
	if plan.Update.FinancialStatus == nil || *plan.Update.FinancialStatus != "partially_paid" {
		t.Fatalf("expected partially_paid, got %v", plan.Update.FinancialStatus)
	}
	if got := plan.Update.ItemTitles["item-basket"]; got != "Strawberry Wicker Rattan Basket" {
		t.Fatalf("expected the basket to take the product title, got %q", got)
	}
	if _, renamed := plan.Update.ItemTitles["item-tote"]; renamed {
		t.Fatalf("the tote title did not change and must not be rewritten")
	}
	if len(plan.Warnings) > 0 {
		t.Fatalf("6 basket units in both places: expected no warnings, got %v", plan.Warnings)
	}
}

// Part of a pre-order billed: the deposit line still holds units, so the item keeps its
// deposit title and the units still add up.
func TestPlanOrderSync_PartlyBilledDepositKeepsItsTitle(t *testing.T) {
	snap := wholesaleSnapshot(387.38, "PAID",
		syncDepositLine("gid://shopify/LineItem/1", 4),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 1),
		syncProductLine("gid://shopify/LineItem/3", basketVariant, "Strawberry Wicker Rattan Basket", 2),
	)

	plan := planOrderSync(syncOrder4308(), snap)

	if _, renamed := plan.Update.ItemTitles["item-basket"]; renamed {
		t.Fatalf("the deposit line still has units; the title must stay")
	}
	if len(plan.Warnings) > 0 {
		t.Fatalf("expected no warnings, got %v", plan.Warnings)
	}
}

// Quantities and added lines are reported, never applied: they carry app-side state.
func TestPlanOrderSync_ReportsQuantityDifferencesAndAddedLines(t *testing.T) {
	snap := wholesaleSnapshot(300, "PARTIALLY_REFUNDED",
		syncDepositLine("gid://shopify/LineItem/1", 6),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 0),
		syncProductLine("gid://shopify/LineItem/9", "gid://shopify/ProductVariant/999", "Mini Basket", 2),
		shopify.OrderSyncLine{ID: "gid://shopify/LineItem/10", Title: "Gift wrap", Quantity: 1, CurrentQuantity: 1},
	)

	plan := planOrderSync(syncOrder4308(), snap)

	joined := strings.Join(plan.Warnings, "\n")
	for _, want := range []string{`"Amy Dollhouse Tote": 1 in the app, 0 in Shopify`, `"Mini Basket" (×2)`, `"Gift wrap" (×1)`} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected a warning containing %q, got:\n%s", want, joined)
		}
	}
	if len(plan.Update.ItemTitles) > 0 {
		t.Fatalf("no titles should change, got %v", plan.Update.ItemTitles)
	}
}

// The upfront pre-order shipping line is money only, never a product.
func TestPlanOrderSync_IgnoresTheUpfrontShippingLine(t *testing.T) {
	shippingDeposit := shopify.OrderSyncLine{
		ID: "gid://shopify/LineItem/5", Title: "Shipping (Pre-Order) - 50%", Quantity: 1, CurrentQuantity: 1,
		CustomAttributes: []shopify.AttributeInput{{Key: "charge_type", Value: preorderShippingDepositChargeType}},
	}
	snap := wholesaleSnapshot(387.38, "PAID",
		syncDepositLine("gid://shopify/LineItem/1", 6),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 1),
		shippingDeposit,
	)

	plan := planOrderSync(syncOrder4308(), snap)

	if len(plan.Warnings) > 0 {
		t.Fatalf("expected no warnings, got %v", plan.Warnings)
	}
}

// A ship-ready unit and a pre-order unit of the same product: the ship-ready line's product
// title must not rename the pre-order item while its deposit is still open.
func TestPlanOrderSync_SplitVariantKeepsDepositTitle(t *testing.T) {
	o := syncOrder4308()
	o.Items = append(o.Items, OrderItem{ID: "item-basket-ready", ShopifyVariantID: basketVariant, Type: "ship_ready",
		Quantity: 1, Title: strPtr("Strawberry Wicker Rattan Basket")})
	snap := wholesaleSnapshot(387.38, "PAID",
		syncDepositLine("gid://shopify/LineItem/1", 6),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 1),
		syncProductLine("gid://shopify/LineItem/4", basketVariant, "Strawberry Wicker Rattan Basket", 1),
	)

	plan := planOrderSync(o, snap)

	if len(plan.Update.ItemTitles) > 0 || len(plan.Warnings) > 0 {
		t.Fatalf("expected nothing to change, got titles %v warnings %v", plan.Update.ItemTitles, plan.Warnings)
	}
}

func TestPlanOrderSync_WarnsWhenCancelledInShopify(t *testing.T) {
	snap := wholesaleSnapshot(387.38, "PAID",
		syncDepositLine("gid://shopify/LineItem/1", 6),
		syncProductLine("gid://shopify/LineItem/2", toteSyncVar, "Amy Dollhouse Tote", 1),
	)
	snap.Cancelled = true

	plan := planOrderSync(syncOrder4308(), snap)

	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "Cancelled in Shopify") {
		t.Fatalf("expected a cancellation warning, got %v", plan.Warnings)
	}
}

func TestIsWebsiteOrderSnapshot(t *testing.T) {
	if isWebsiteOrderSnapshot(&shopify.OrderSyncSnapshot{}) {
		t.Fatal("an order without source=wholesale is not a website order")
	}
	if !isWebsiteOrderSnapshot(wholesaleSnapshot(0, "PAID")) {
		t.Fatal("source=wholesale marks a website order")
	}
}
