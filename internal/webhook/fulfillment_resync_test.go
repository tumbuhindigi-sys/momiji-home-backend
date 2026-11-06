package webhook

import (
	"context"
	"testing"

	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/order"
	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/platform/shopify"
)

type resyncShopClient struct {
	shopify.Client
	fulfillments []shopify.OrderFulfillmentData
}

func (c *resyncShopClient) FetchOrderFulfillments(context.Context, string) ([]shopify.OrderFulfillmentData, error) {
	return c.fulfillments, nil
}

type resyncEditor struct {
	shopify.OrderEditor
	state *shopify.OrderBalanceState
}

func (e *resyncEditor) GetOrderBalanceState(context.Context, string) (*shopify.OrderBalanceState, error) {
	return e.state, nil
}

type resyncStore struct {
	recordingFulfillmentStore
	shipments []order.PreorderShipment
	balance   []order.PreorderBalanceLine
}

func (s *resyncStore) GetOrder(context.Context, string, string) (*order.Order, error) {
	return s.order, nil
}
func (s *resyncStore) GetPreorderShipments(context.Context, string) ([]order.PreorderShipment, error) {
	return s.shipments, nil
}
func (s *resyncStore) GetBalanceLinesByOrderID(context.Context, string) ([]order.PreorderBalanceLine, error) {
	return s.balance, nil
}
func (s *resyncStore) LinkBalanceLines(_ context.Context, lines []order.PreorderBalanceLine) (int, error) {
	s.balance = append(s.balance, lines...)
	return len(lines), nil
}

func newResync4308() (*service, *resyncStore) {
	o := order4308()
	sid := "7334904561967"
	depositLine := "gid://shopify/LineItem/100"
	o.ShopifyOrderID = &sid
	o.Items[1].ShopifyLineItemID = &depositLine
	price := 71.0
	o.Items[1].UnitPrice = &price

	store := &resyncStore{
		recordingFulfillmentStore: recordingFulfillmentStore{fulfillmentTestStore: fulfillmentTestStore{order: o}},
		shipments: []order.PreorderShipment{{
			ID: "ship-sept", OrderID: o.ID,
			PackingItems: []order.PreorderPackingItem{{OrderLineItemID: "item-basket", Quantity: 6}},
		}},
	}

	tracks := []string{"1ZK1120XP220189262", "1ZK1120XP222691652", "1ZK1120XP229329700", "1ZK1120XP231172099", "1ZK1120XP236929487", "1ZK1120XP224101875"}
	var fs []shopify.OrderFulfillmentData
	fs = append(fs, shopify.OrderFulfillmentData{ // F1, ship-ready, delivered
		ID: "gid://shopify/Fulfillment/1", Status: "SUCCESS", DisplayStatus: "DELIVERED", TrackingNumber: "1ZK1120X0327101347", TrackingCompany: "UPS",
		LineItems: []shopify.OrderFulfillmentLineData{{LineItemID: "gid://shopify/LineItem/99", VariantGID: "gid://shopify/ProductVariant/111", Title: "Amy Dollhouse Tote", Quantity: 1}},
	})
	fs = append(fs, shopify.OrderFulfillmentData{ // F2, cancelled
		ID: "gid://shopify/Fulfillment/2", Status: "CANCELLED", TrackingNumber: "1ZCANCELLED",
		LineItems: []shopify.OrderFulfillmentLineData{{LineItemID: "gid://shopify/LineItem/201", VariantGID: "gid://shopify/ProductVariant/40113115562069", Title: "Strawberry Wicker Rattan Basket", Quantity: 1}},
	})
	var lines []shopify.OrderLineState
	lines = append(lines, shopify.OrderLineState{ID: depositLine, Quantity: 6, CurrentQuantity: 0})
	for i, tn := range tracks {
		lineID := "gid://shopify/LineItem/" + string(rune('A'+i))
		lines = append(lines, shopify.OrderLineState{ID: lineID, VariantID: "gid://shopify/ProductVariant/40113115562069", Quantity: 1, CurrentQuantity: 1})
		fs = append(fs, shopify.OrderFulfillmentData{
			ID: "gid://shopify/Fulfillment/" + string(rune('3'+i)), Status: "SUCCESS", DisplayStatus: "IN_TRANSIT",
			TrackingNumber: tn, TrackingCompany: "UPS",
			LineItems: []shopify.OrderFulfillmentLineData{{LineItemID: lineID, VariantGID: "gid://shopify/ProductVariant/40113115562069", SKU: "SM-SB-NT", Title: "Strawberry Wicker Rattan Basket", Quantity: 1}},
		})
	}

	svc := &service{
		orderStore:  store,
		shopClient:  &resyncShopClient{fulfillments: fs},
		orderEditor: &resyncEditor{state: &shopify.OrderBalanceState{LineItems: lines}},
	}
	return svc, store
}

func TestSyncOrderFulfillments_Order4308(t *testing.T) {
	svc, store := newResync4308()

	res, err := svc.SyncOrderFulfillments(context.Background(), "order-4308")
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 6 || res.Skipped != 1 || res.UnmatchedLines != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.BalanceLinesLinked != 6 || len(store.balance) != 6 {
		t.Fatalf("expected 6 balance lines linked, got %d (%d stored)", res.BalanceLinesLinked, len(store.balance))
	}
	for _, l := range store.balance {
		if l.ShipmentID != "ship-sept" || l.OrderLineItemID != "item-basket" || l.UnitPrice != 71 {
			t.Fatalf("bad balance line: %+v", l)
		}
	}
	if len(store.fulfillments) != 6 {
		t.Fatalf("expected 6 pre-order fulfillments, got %d", len(store.fulfillments))
	}

	// A second click changes nothing.
	res2, err := svc.SyncOrderFulfillments(context.Background(), "order-4308")
	if err != nil {
		t.Fatal(err)
	}
	if res2.Created != 0 || res2.BalanceLinesLinked != 0 || len(store.fulfillments) != 6 || store.decrements != 6 {
		t.Fatalf("second sync not idempotent: %+v fulfillments=%d decrements=%d", res2, len(store.fulfillments), store.decrements)
	}
}

func TestReconcileManualEdits_AmbiguousShipmentNotLinked(t *testing.T) {
	svc, store := newResync4308()
	store.shipments = append(store.shipments, order.PreorderShipment{
		ID: "ship-oct", PackingItems: []order.PreorderPackingItem{{OrderLineItemID: "item-basket", Quantity: 6}},
	})
	if n := svc.ReconcileManualEdits(context.Background(), store.order); n != 0 || len(store.balance) != 0 {
		t.Fatalf("ambiguous shipment must not be linked, linked=%d", n)
	}
}
