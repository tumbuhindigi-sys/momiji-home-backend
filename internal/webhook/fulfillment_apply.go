package webhook

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/order"
	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/platform/shopify"
)

// NormalizedFulfillment is a Shopify fulfillment in the shape both the fulfillment webhook
// and the admin "Sync from Shopify" action feed into applyShopifyFulfillment.
type NormalizedFulfillment struct {
	ID              int64
	Status          string // success, cancelled, error, failure, pending, open
	ShipmentStatus  string
	TrackingNumber  string
	TrackingURL     string
	TrackingCompany string
	LineItems       []NormalizedFulfillmentLine
}

type NormalizedFulfillmentLine struct {
	LineItemID int64
	VariantID  int64
	SKU        string
	Title      string
	Quantity   int
}

// ApplyResult says what applyShopifyFulfillment did with one fulfillment.
type ApplyResult struct {
	Created        bool
	Updated        bool
	Skipped        bool
	UnmatchedLines int
}

func normalizeFulfillmentWebhook(p ShopifyFulfillmentWebhook) NormalizedFulfillment {
	tn := p.TrackingNumber
	if tn == "" && len(p.TrackingNumbers) > 0 {
		tn = p.TrackingNumbers[0]
	}
	tu := ""
	if len(p.TrackingURLs) > 0 {
		tu = p.TrackingURLs[0]
	}
	nf := NormalizedFulfillment{
		ID:              p.ID,
		Status:          p.Status,
		ShipmentStatus:  p.ShipmentStatus,
		TrackingNumber:  tn,
		TrackingURL:     tu,
		TrackingCompany: p.TrackingCompany,
	}
	for _, li := range p.LineItems {
		nf.LineItems = append(nf.LineItems, NormalizedFulfillmentLine{
			LineItemID: li.ID,
			VariantID:  li.VariantID,
			SKU:        li.SKU,
			Title:      li.Title,
			Quantity:   li.Quantity,
		})
	}
	return nf
}

func (s *service) HandleFulfillment(ctx context.Context, payload ShopifyFulfillmentWebhook) error {
	slog.InfoContext(ctx, "Processing Shopify Fulfillment webhook", slog.Int64("fulfillment_id", payload.ID), slog.Int64("order_id", payload.OrderID))

	shopOrderID := fmt.Sprintf("%d", payload.OrderID)
	o, err := s.orderStore.GetOrderByShopifyID(ctx, shopOrderID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to look up order for fulfillment",
			slog.String("shopify_order_id", shopOrderID),
			slog.Any("error", err))
		return nil
	}
	if o == nil {
		// Expected for pre-order balance orders, which the app fulfills itself and does
		// not track as orders of their own.
		slog.InfoContext(ctx, "Fulfillment for an order the app does not track; skipping", slog.String("shopify_order_id", shopOrderID))
		return nil
	}

	_, err = s.applyShopifyFulfillment(ctx, o, normalizeFulfillmentWebhook(payload))
	return err
}

// stripPreorderTitle reduces a deposit line title such as
// "[PREORDER] Strawberry Wicker Rattan Basket (Deposit 50%)" to the product title,
// lowercased, so it can be compared with the product line that replaces it.
func stripPreorderTitle(title string) string {
	t := strings.TrimSpace(strings.ToLower(title))
	t = strings.TrimSpace(strings.TrimPrefix(t, "[preorder]"))
	if i := strings.LastIndex(t, "(deposit"); i >= 0 && strings.HasSuffix(t, ")") {
		t = strings.TrimSpace(t[:i])
	}
	return t
}

// matchFulfillmentLine finds the order item a Shopify fulfillment line ships.
// remaining holds, per pre-order item, how many units are not yet in any recorded fulfillment;
// it lets a variant-only match skip items already fully shipped.
func matchFulfillmentLine(li NormalizedFulfillmentLine, items []order.OrderItem, balanceLineToItem map[string]string, remaining map[string]int) (order.OrderItem, bool) {
	// 1. Product lines a balance edit added, by line ID.
	if id, ok := balanceLineToItem[strconv.FormatInt(li.LineItemID, 10)]; ok {
		for _, it := range items {
			if it.ID == id {
				return it, true
			}
		}
	}

	variantGID := fmt.Sprintf("gid://shopify/ProductVariant/%d", li.VariantID)

	// 2. Same variant and same title (any item type).
	for _, it := range items {
		if it.ShopifyVariantID != variantGID {
			continue
		}
		if it.Title != nil && *it.Title != "" && li.Title != "" && *it.Title != li.Title {
			continue
		}
		return it, true
	}

	// 3. Pre-order items: the deposit line is often replaced by a product line with a
	// different title (manual order edits in Shopify). Same variant is enough, as long as
	// the item still has units left to ship.
	if li.VariantID != 0 {
		var fallback *order.OrderItem
		for i, it := range items {
			if it.Type != "pre_order" || it.ShopifyVariantID != variantGID {
				continue
			}
			if remaining[it.ID] > 0 {
				return it, true
			}
			if fallback == nil {
				fallback = &items[i]
			}
		}
		if fallback != nil {
			return *fallback, true
		}
	}

	// 4. Pre-order items by product title with the deposit decoration stripped.
	if li.Title != "" {
		want := stripPreorderTitle(li.Title)
		for _, it := range items {
			if it.Type == "pre_order" && it.Title != nil && stripPreorderTitle(*it.Title) == want {
				return it, true
			}
		}
	}
	return order.OrderItem{}, false
}

// applyShopifyFulfillment records one Shopify fulfillment against an app order. It is
// idempotent per Shopify fulfillment ID: applying the same fulfillment again only refreshes
// tracking and status, it never adds a sequence number or decrements FO lines twice.
func (s *service) applyShopifyFulfillment(ctx context.Context, o *order.Order, nf NormalizedFulfillment) (ApplyResult, error) {
	var res ApplyResult
	shopifyFID := fmt.Sprintf("gid://shopify/Fulfillment/%d", nf.ID)

	if nf.Status == "cancelled" || nf.Status == "error" || nf.Status == "failure" {
		slog.InfoContext(ctx, "Skipping Shopify fulfillment that did not ship",
			slog.String("order_id", o.ID), slog.String("shopify_fulfillment_id", shopifyFID), slog.String("status", nf.Status))
		res.Skipped = true
		return res, nil
	}

	var lastEvent string
	itemStatus := "shipped"
	shipmentStatus := nf.ShipmentStatus

	switch nf.ShipmentStatus {
	case "label_printed":
		lastEvent = "Shipping label printed"
	case "label_purchased":
		lastEvent = "Shipping label purchased"
	case "attempted_delivery":
		lastEvent = "Delivery attempted"
	case "ready_for_pickup":
		lastEvent = "Ready for pickup"
	case "picked_up":
		lastEvent = "Package picked up"
	case "in_transit":
		lastEvent = "Package in transit"
	case "out_for_delivery":
		lastEvent = "Out for delivery"
	case "delivered":
		lastEvent = "Delivered"
		itemStatus = "delivered"
	case "failure":
		lastEvent = "Delivery failed"
	default:
		lastEvent = "Package departed from facility"
	}

	if nf.TrackingNumber == "" && nf.Status == "success" {
		lastEvent = "Delivered"
		itemStatus = "delivered"
		shipmentStatus = "delivered"
	}

	now := time.Now()
	fulfillmentStatus := "fulfilled"
	if itemStatus == "delivered" {
		fulfillmentStatus = "delivered"
	}

	const (
		shipReadyStepShipped   = 3
		shipReadyStepDelivered = 4
		preOrderStepShipped    = 4
		preOrderStepDelivered  = 5
	)

	// Existing fulfillments: whether this one is already recorded, and how many units of
	// each item other fulfillments already cover.
	var existing *order.Fulfillment
	fulfilledQty := make(map[string]int)
	if fs, err := s.orderStore.GetFulfillmentsByOrderID(ctx, o.ID); err != nil {
		slog.WarnContext(ctx, "Failed to load existing fulfillments", slog.String("order_id", o.ID), slog.Any("error", err))
	} else {
		for i := range fs {
			if fs[i].ShopifyFulfillmentID != nil && *fs[i].ShopifyFulfillmentID == shopifyFID {
				existing = &fs[i]
				continue
			}
			for _, fli := range fs[i].LineItems {
				fulfilledQty[fli.OrderLineItemID] += fli.Quantity
			}
		}
	}
	remaining := make(map[string]int)
	for _, it := range o.Items {
		if it.Type == "pre_order" {
			remaining[it.ID] = it.Quantity - fulfilledQty[it.ID]
		}
	}

	// Product lines a balance edit added carry the product title, not the deposit title the
	// item was stored with, so they are matched by line ID first.
	balanceLineToItem := make(map[string]string)
	if lines, err := s.orderStore.GetBalanceLinesByOrderID(ctx, o.ID); err != nil {
		slog.WarnContext(ctx, "Failed to load balance lines for fulfillment", slog.String("order_id", o.ID), slog.Any("error", err))
	} else {
		for _, l := range lines {
			balanceLineToItem[shopify.GIDNumericID(l.ShopifyLineItemID)] = l.OrderLineItemID
		}
	}

	var flis []order.FulfillmentLineItem
	matchedAny := false

	for _, li := range nf.LineItems {
		dbItem, ok := matchFulfillmentLine(li, o.Items, balanceLineToItem, remaining)
		if !ok || (dbItem.Type != "pre_order" && dbItem.Type != "ship_ready") {
			res.UnmatchedLines++
			slog.WarnContext(ctx, "Fulfillment line not matched to any order item",
				slog.String("order_id", o.ID),
				slog.String("order_number", o.OrderNumber),
				slog.String("shopify_fulfillment_id", shopifyFID),
				slog.Int64("line_item_id", li.LineItemID),
				slog.Int64("variant_id", li.VariantID),
				slog.String("sku", li.SKU),
				slog.String("title", li.Title))
			continue
		}
		matchedAny = true
		itemID := dbItem.ID

		qty := li.Quantity
		if qty <= 0 {
			qty = 1
		}

		var step int
		if dbItem.Type == "pre_order" {
			flis = append(flis, order.FulfillmentLineItem{OrderLineItemID: itemID, Quantity: qty})
			remaining[itemID] -= qty
			step = preOrderStepShipped
			if itemStatus == "delivered" {
				step = preOrderStepDelivered
			}
		} else {
			step = shipReadyStepShipped
			if itemStatus == "delivered" {
				step = shipReadyStepDelivered
			}
		}

		if err := s.orderStore.UpdateOrderItemTracking(ctx, itemID, nf.TrackingNumber, nf.TrackingURL, nf.TrackingCompany, lastEvent, itemStatus, step, &now); err != nil {
			slog.WarnContext(ctx, "Failed to update line item tracking from fulfillment", slog.String("item_id", itemID), slog.Any("error", err))
			continue
		}

		if itemStatus == "delivered" {
			received := dbItem.ItemsReceived + qty
			if existing != nil && existing.Status == "delivered" {
				received = dbItem.ItemsReceived // already counted
			}
			if dbItem.Quantity > 0 && received > dbItem.Quantity {
				received = dbItem.Quantity
			}
			if received < qty {
				received = qty
			}
			if err := s.orderStore.UpdateOrderItemReceived(ctx, itemID, received, step); err != nil {
				slog.WarnContext(ctx, "Failed to update items_received from fulfillment", slog.String("item_id", itemID), slog.Any("error", err))
			}
			dbItem.ItemsReceived = received
		}

		for i, it := range o.Items {
			if it.ID == itemID {
				o.Items[i].ItemStatus = itemStatus
				o.Items[i].FulfillmentStep = step
				if itemStatus == "delivered" {
					o.Items[i].ItemsReceived = dbItem.ItemsReceived
				}
				break
			}
		}
	}

	if !matchedAny && len(nf.LineItems) > 0 {
		slog.ErrorContext(ctx, "No line of the Shopify fulfillment matched an order item; tracking not recorded",
			slog.String("order_id", o.ID),
			slog.String("order_number", o.OrderNumber),
			slog.String("shopify_fulfillment_id", shopifyFID),
			slog.String("tracking_number", nf.TrackingNumber))
	}

	if len(flis) > 0 {
		tn, tu, tc, ss := nf.TrackingNumber, nf.TrackingURL, nf.TrackingCompany, shipmentStatus
		f := &order.Fulfillment{
			OrderID:              o.ID,
			ShopifyFulfillmentID: &shopifyFID,
			TrackingNumber:       &tn,
			TrackingURL:          &tu,
			TrackingCompany:      &tc,
			ShipmentStatus:       &ss,
			Status:               fulfillmentStatus,
			FulfilledAt:          &now,
		}
		if existing != nil {
			f.SequenceNumber = existing.SequenceNumber
			f.FulfilledAt = existing.FulfilledAt
		} else {
			seq, _ := s.orderStore.GetNextFulfillmentSequence(ctx, o.ID)
			f.SequenceNumber = seq
		}
		if itemStatus == "delivered" {
			f.DeliveredAt = &now
			if existing != nil && existing.DeliveredAt != nil {
				f.DeliveredAt = existing.DeliveredAt
			}
		}
		if err := s.orderStore.UpsertFulfillmentByShopifyID(ctx, f, flis); err != nil {
			slog.ErrorContext(ctx, "Failed to upsert fulfillment", slog.Any("error", err))
		} else if existing != nil {
			res.Updated = true
		} else {
			res.Created = true
		}

		// FO lines only shrink the first time a fulfillment is recorded.
		if existing == nil {
			for _, fli := range flis {
				folis, _ := s.orderStore.GetFOLIByOrderLineItemIDs(ctx, o.ID, []string{fli.OrderLineItemID})
				for _, foli := range folis {
					_ = s.orderStore.DecrementFOLIRemaining(ctx, foli.ID, fli.Quantity)
				}
			}
		}
	} else if matchedAny {
		res.Updated = true // ship-ready items only: tracking stored on the items
	}

	allDelivered := len(o.Items) > 0
	for _, it := range o.Items {
		if it.ItemStatus != "delivered" {
			allDelivered = false
			break
		}
	}

	if allDelivered {
		if err := s.orderStore.UpdateOrderStatus(ctx, o.ID, "completed", o.FinancialStatus, "fulfilled"); err != nil {
			slog.ErrorContext(ctx, "Failed to update master order status to completed during Shopify fulfillment", slog.String("order_id", o.ID), slog.Any("error", err))
		}
	} else if o.AggregateStatus != "completed" {
		if err := s.orderStore.UpdateOrderStatus(ctx, o.ID, "on_progress", o.FinancialStatus, "in_progress"); err != nil {
			slog.ErrorContext(ctx, "Failed to update master order status during Shopify fulfillment", slog.String("order_id", o.ID), slog.Any("error", err))
		}
	}

	return res, nil
}
