package webhook

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/order"
	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/platform/shopify"
	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/shared/apierror"
)

// balanceLineLinker is implemented by the Postgres order store. It is asserted rather than
// added to order.Store so the many store test doubles need no change.
type balanceLineLinker interface {
	LinkBalanceLines(ctx context.Context, lines []order.PreorderBalanceLine) (int, error)
}

var _ order.FulfillmentResyncer = (*service)(nil)

// SyncOrderFulfillments is the admin "Sync from Shopify" action: it links product lines a
// manual edit added, refreshes fulfillment orders, then applies every Shopify fulfillment
// of the order. Safe to repeat.
func (s *service) SyncOrderFulfillments(ctx context.Context, orderID string) (*order.FulfillmentSyncResult, error) {
	o, err := s.orderStore.GetOrder(ctx, orderID, "")
	if err != nil {
		return nil, apierror.ErrInternal
	}
	if o == nil {
		return nil, apierror.ErrNotFound
	}
	if o.ShopifyOrderID == nil || *o.ShopifyOrderID == "" {
		return nil, apierror.New(http.StatusBadRequest, "invalid_request", "Order has no Shopify order ID")
	}
	if s.shopClient == nil {
		return nil, apierror.ErrInternal
	}

	result := &order.FulfillmentSyncResult{}
	result.BalanceLinesLinked = s.ReconcileManualEdits(ctx, o)

	if s.fulfillmentSync != nil {
		if err := s.fulfillmentSync.SyncFulfillmentOrdersFromShopify(ctx, o.ID, *o.ShopifyOrderID); err != nil {
			slog.WarnContext(ctx, "FO sync failed during fulfillment resync", slog.String("order_id", o.ID), slog.Any("error", err))
		}
	}

	fulfillments, err := s.shopClient.FetchOrderFulfillments(ctx, *o.ShopifyOrderID)
	if err != nil {
		return nil, apierror.New(http.StatusBadGateway, "shopify_error", err.Error())
	}

	for _, f := range fulfillments {
		nf, ok := normalizeOrderFulfillment(f)
		if !ok {
			result.Skipped++
			continue
		}
		res, err := s.applyShopifyFulfillment(ctx, o, nf)
		if err != nil {
			return nil, apierror.ErrInternal
		}
		switch {
		case res.Skipped:
			result.Skipped++
		case res.Created:
			result.Created++
		case res.Updated:
			result.Updated++
		}
		result.UnmatchedLines += res.UnmatchedLines
	}

	slog.InfoContext(ctx, "Synced fulfillments from Shopify",
		slog.String("order_id", o.ID),
		slog.String("order_number", o.OrderNumber),
		slog.Int("created", result.Created),
		slog.Int("updated", result.Updated),
		slog.Int("skipped", result.Skipped),
		slog.Int("unmatched_lines", result.UnmatchedLines),
		slog.Int("balance_lines_linked", result.BalanceLinesLinked))
	return result, nil
}

func gidInt(gid string) int64 {
	n, _ := strconv.ParseInt(shopify.GIDNumericID(gid), 10, 64)
	return n
}

// normalizeOrderFulfillment maps a GraphQL fulfillment onto the webhook's REST vocabulary
// (lowercase status, snake_case shipment status).
func normalizeOrderFulfillment(f shopify.OrderFulfillmentData) (NormalizedFulfillment, bool) {
	id := gidInt(f.ID)
	if id == 0 {
		return NormalizedFulfillment{}, false
	}
	shipment := strings.ToLower(f.DisplayStatus)
	switch shipment {
	case "fulfilled", "marked_as_fulfilled", "not_delivered", "canceled", "":
		// Not a carrier event; leave it to the default "departed" wording.
		if shipment == "not_delivered" {
			shipment = "failure"
		} else {
			shipment = ""
		}
	}
	nf := NormalizedFulfillment{
		ID:              id,
		Status:          strings.ToLower(f.Status),
		ShipmentStatus:  shipment,
		TrackingNumber:  f.TrackingNumber,
		TrackingURL:     f.TrackingURL,
		TrackingCompany: f.TrackingCompany,
	}
	for _, li := range f.LineItems {
		nf.LineItems = append(nf.LineItems, NormalizedFulfillmentLine{
			LineItemID: gidInt(li.LineItemID),
			VariantID:  gidInt(li.VariantGID),
			SKU:        li.SKU,
			Title:      li.Title,
			Quantity:   li.Quantity,
		})
	}
	return nf, true
}

// ReconcileManualEdits links product lines that replaced a pre-order deposit line outside
// the app (a manual order edit in Shopify admin) to the pre-order item they bill, as
// preorder_balance_lines rows. Lines whose shipment group is ambiguous are only logged.
// Returns how many lines were linked.
func (s *service) ReconcileManualEdits(ctx context.Context, o *order.Order) int {
	linker, ok := s.orderStore.(balanceLineLinker)
	if !ok || s.orderEditor == nil || o.ShopifyOrderID == nil || *o.ShopifyOrderID == "" {
		return 0
	}

	preorderByVariant := make(map[string][]order.OrderItem)
	depositLines := make(map[string]bool)
	for _, it := range o.Items {
		if it.Type != "pre_order" {
			continue
		}
		preorderByVariant[it.ShopifyVariantID] = append(preorderByVariant[it.ShopifyVariantID], it)
		if it.ShopifyLineItemID != nil {
			depositLines[shopify.GIDNumericID(*it.ShopifyLineItemID)] = true
		}
	}
	if len(preorderByVariant) == 0 {
		return 0
	}

	existing, err := s.orderStore.GetBalanceLinesByOrderID(ctx, o.ID)
	if err != nil {
		slog.WarnContext(ctx, "Manual edit reconcile: failed to load balance lines", slog.String("order_id", o.ID), slog.Any("error", err))
		return 0
	}
	linked := make(map[string]bool)
	linkedQty := make(map[string]int) // shipmentID|itemID -> qty
	for _, l := range existing {
		linked[shopify.GIDNumericID(l.ShopifyLineItemID)] = true
		linkedQty[l.ShipmentID+"|"+l.OrderLineItemID] += l.Quantity
	}

	shipments, err := s.orderStore.GetPreorderShipments(ctx, o.ID)
	if err != nil {
		slog.WarnContext(ctx, "Manual edit reconcile: failed to load shipments", slog.String("order_id", o.ID), slog.Any("error", err))
		return 0
	}

	state, err := s.orderEditor.GetOrderBalanceState(ctx, *o.ShopifyOrderID)
	if err != nil || state == nil {
		slog.WarnContext(ctx, "Manual edit reconcile: failed to load Shopify order lines", slog.String("order_id", o.ID), slog.Any("error", err))
		return 0
	}

	var toLink []order.PreorderBalanceLine
	for _, li := range state.LineItems {
		key := shopify.GIDNumericID(li.ID)
		if li.CurrentQuantity <= 0 || li.VariantID == "" || linked[key] || depositLines[key] {
			continue
		}
		items := preorderByVariant[li.VariantID]
		if len(items) != 1 {
			if len(items) > 1 {
				slog.WarnContext(ctx, "Manual edit reconcile: several pre-order items share the variant; not linking",
					slog.String("order_id", o.ID), slog.String("line_item_id", li.ID), slog.String("variant_id", li.VariantID))
			}
			continue
		}
		it := items[0]

		// The shipment groups that pack this item and still have room for more balance lines.
		var candidates []order.PreorderShipment
		for _, sh := range shipments {
			for _, p := range sh.PackingItems {
				if p.OrderLineItemID == it.ID && linkedQty[sh.ID+"|"+it.ID] < p.Quantity {
					candidates = append(candidates, sh)
					break
				}
			}
		}
		if len(candidates) != 1 {
			slog.WarnContext(ctx, "Manual edit reconcile: shipment group for product line is ambiguous; not linking",
				slog.String("order_id", o.ID), slog.String("line_item_id", li.ID), slog.String("item_id", it.ID), slog.Int("candidates", len(candidates)))
			continue
		}
		unit := 0.0
		if it.UnitPrice != nil {
			unit = *it.UnitPrice
		}
		toLink = append(toLink, order.PreorderBalanceLine{
			ShipmentID:        candidates[0].ID,
			OrderLineItemID:   it.ID,
			ShopifyLineItemID: li.ID,
			Quantity:          li.CurrentQuantity,
			UnitPrice:         unit,
		})
		linkedQty[candidates[0].ID+"|"+it.ID] += li.CurrentQuantity
	}
	if len(toLink) == 0 {
		return 0
	}

	added, err := linker.LinkBalanceLines(ctx, toLink)
	if err != nil {
		slog.ErrorContext(ctx, "Manual edit reconcile: failed to save balance lines", slog.String("order_id", o.ID), slog.Any("error", err))
		return 0
	}
	slog.InfoContext(ctx, "Linked product lines from a manual Shopify order edit",
		slog.String("order_id", o.ID), slog.String("order_number", o.OrderNumber), slog.Int("lines", added))
	return added
}

// HandleOrderEdited reacts to the orders/edited webhook: a staff edit in Shopify admin may
// have replaced deposit lines with product lines the app needs to know about.
func (s *service) HandleOrderEdited(ctx context.Context, payload ShopifyOrderEditedWebhook) error {
	shopOrderID := strconv.FormatInt(payload.OrderEdit.OrderID, 10)
	o, err := s.orderStore.GetOrderByShopifyID(ctx, shopOrderID)
	if err != nil {
		slog.ErrorContext(ctx, "orders/edited: failed to look up order", slog.String("shopify_order_id", shopOrderID), slog.Any("error", err))
		return nil
	}
	if o == nil {
		return nil
	}
	s.ReconcileManualEdits(ctx, o)
	return nil
}
