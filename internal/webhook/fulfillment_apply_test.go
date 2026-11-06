package webhook

import (
	"context"
	"testing"

	"github.com/tumbuhindigi-sys/momiji-home-backend/internal/order"
)

// recordingFulfillmentStore keeps upserted fulfillments so repeated applies can be checked.
type recordingFulfillmentStore struct {
	fulfillmentTestStore
	fulfillments []order.Fulfillment
	decrements   int
	nextSeq      int
}

func (s *recordingFulfillmentStore) GetFulfillmentsByOrderID(context.Context, string) ([]order.Fulfillment, error) {
	return s.fulfillments, nil
}

func (s *recordingFulfillmentStore) GetNextFulfillmentSequence(context.Context, string) (int, error) {
	s.nextSeq++
	return s.nextSeq, nil
}

func (s *recordingFulfillmentStore) UpsertFulfillmentByShopifyID(_ context.Context, f *order.Fulfillment, lines []order.FulfillmentLineItem) error {
	s.upsertFulfillment = true
	for i := range s.fulfillments {
		if *s.fulfillments[i].ShopifyFulfillmentID == *f.ShopifyFulfillmentID {
			s.fulfillments[i].TrackingNumber = f.TrackingNumber
			s.fulfillments[i].Status = f.Status
			return nil
		}
	}
	cp := *f
	cp.LineItems = append([]order.FulfillmentLineItem(nil), lines...)
	s.fulfillments = append(s.fulfillments, cp)
	return nil
}

func (s *recordingFulfillmentStore) GetFOLIByOrderLineItemIDs(context.Context, string, []string) ([]order.FulfillmentOrderLineItem, error) {
	return []order.FulfillmentOrderLineItem{{ID: "foli-1"}}, nil
}

func (s *recordingFulfillmentStore) DecrementFOLIRemaining(context.Context, string, int) error {
	s.decrements++
	return nil
}

// Order #4308: deposit line replaced by a product line through a manual Shopify edit,
// so the fulfillment title differs and no balance line exists.
func order4308() *order.Order {
	depositTitle := "[PREORDER] Strawberry Wicker Rattan Basket (Deposit 50%)"
	toteTitle := "Amy Dollhouse Tote"
	return &order.Order{
		ID:              "order-4308",
		OrderNumber:     "4308",
		FinancialStatus: "paid",
		AggregateStatus: "on_progress",
		Items: []order.OrderItem{
			{ID: "item-tote", Type: "ship_ready", ShopifyVariantID: "gid://shopify/ProductVariant/111", Title: &toteTitle, Quantity: 1, ItemStatus: "delivered"},
			{ID: "item-basket", Type: "pre_order", ShopifyVariantID: "gid://shopify/ProductVariant/40113115562069", Title: &depositTitle, Quantity: 6, FulfillmentStep: 4},
		},
	}
}

func basketFulfillment(id int64, tracking string) ShopifyFulfillmentWebhook {
	return ShopifyFulfillmentWebhook{
		ID: id, OrderID: 7334904561967, Status: "success",
		TrackingCompany: "UPS", TrackingNumber: tracking, ShipmentStatus: "in_transit",
		LineItems: []ShopifyOrderLineItem{{ID: 900 + id, VariantID: 40113115562069, Title: "Strawberry Wicker Rattan Basket", SKU: "SM-SB-NT", Quantity: 1}},
	}
}

func TestHandleFulfillment_ManualEditProductLineMatchesPreorderByVariant(t *testing.T) {
	store := &recordingFulfillmentStore{fulfillmentTestStore: fulfillmentTestStore{order: order4308()}}
	svc := &service{orderStore: store}

	if err := svc.HandleFulfillment(context.Background(), basketFulfillment(3, "1ZK1120XP220189262")); err != nil {
		t.Fatal(err)
	}
	if len(store.fulfillments) != 1 {
		t.Fatalf("expected 1 fulfillment recorded, got %d", len(store.fulfillments))
	}
	if got := store.fulfillments[0].LineItems[0].OrderLineItemID; got != "item-basket" {
		t.Fatalf("matched wrong item: %s", got)
	}
	if len(store.trackingCalls) != 1 || store.trackingCalls[0].fulfillmentStep != 4 || store.trackingCalls[0].trackingNumber != "1ZK1120XP220189262" {
		t.Fatalf("unexpected tracking calls: %+v", store.trackingCalls)
	}
}

func TestHandleFulfillment_SixPackagesRecordSixFulfillments(t *testing.T) {
	store := &recordingFulfillmentStore{fulfillmentTestStore: fulfillmentTestStore{order: order4308()}}
	svc := &service{orderStore: store}

	tracks := []string{"1ZK1120XP220189262", "1ZK1120XP222691652", "1ZK1120XP229329700", "1ZK1120XP231172099", "1ZK1120XP236929487", "1ZK1120XP224101875"}
	for i, tn := range tracks {
		if err := svc.HandleFulfillment(context.Background(), basketFulfillment(int64(3+i), tn)); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.fulfillments) != 6 {
		t.Fatalf("expected 6 fulfillments, got %d", len(store.fulfillments))
	}
	for i, f := range store.fulfillments {
		if *f.TrackingNumber != tracks[i] || f.SequenceNumber != i+1 {
			t.Fatalf("fulfillment %d: tracking=%s seq=%d", i, *f.TrackingNumber, f.SequenceNumber)
		}
	}
}

func TestApplyShopifyFulfillment_IsIdempotent(t *testing.T) {
	store := &recordingFulfillmentStore{fulfillmentTestStore: fulfillmentTestStore{order: order4308()}}
	svc := &service{orderStore: store}

	for i := 0; i < 2; i++ {
		res, err := svc.applyShopifyFulfillment(context.Background(), store.order, normalizeFulfillmentWebhook(basketFulfillment(3, "1ZK1120XP220189262")))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && !res.Created {
			t.Fatalf("first apply should create, got %+v", res)
		}
		if i == 1 && !res.Updated {
			t.Fatalf("second apply should update, got %+v", res)
		}
	}
	if len(store.fulfillments) != 1 {
		t.Fatalf("expected 1 fulfillment after two applies, got %d", len(store.fulfillments))
	}
	if store.decrements != 1 {
		t.Fatalf("FO line decremented %d times, want 1", store.decrements)
	}
	if store.nextSeq != 1 {
		t.Fatalf("sequence requested %d times, want 1", store.nextSeq)
	}
}

func TestApplyShopifyFulfillment_SkipsCancelled(t *testing.T) {
	store := &recordingFulfillmentStore{fulfillmentTestStore: fulfillmentTestStore{order: order4308()}}
	svc := &service{orderStore: store}

	p := basketFulfillment(2, "1ZCANCELLED")
	p.Status = "cancelled"
	res, err := svc.applyShopifyFulfillment(context.Background(), store.order, normalizeFulfillmentWebhook(p))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || len(store.fulfillments) != 0 || len(store.trackingCalls) != 0 {
		t.Fatalf("cancelled fulfillment should be skipped: res=%+v fulfillments=%d", res, len(store.fulfillments))
	}
}

func TestHandleFulfillment_ShipReadyStillRequiresTitleMatch(t *testing.T) {
	store := &recordingFulfillmentStore{fulfillmentTestStore: fulfillmentTestStore{order: order4308()}}
	svc := &service{orderStore: store}

	err := svc.HandleFulfillment(context.Background(), ShopifyFulfillmentWebhook{
		ID: 50, OrderID: 1, Status: "success", TrackingNumber: "1ZOTHER", ShipmentStatus: "in_transit",
		LineItems: []ShopifyOrderLineItem{{VariantID: 111, Title: "Some Other Product", Quantity: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.trackingCalls) != 0 {
		t.Fatalf("ship_ready item must not match a different title: %+v", store.trackingCalls)
	}
}

func TestStripPreorderTitle(t *testing.T) {
	cases := map[string]string{
		"[PREORDER] Strawberry Wicker Rattan Basket (Deposit 50%)": "strawberry wicker rattan basket",
		"Strawberry Wicker Rattan Basket":                          "strawberry wicker rattan basket",
		"  [preorder]  Basket (Deposit 30%) ":                      "basket",
	}
	for in, want := range cases {
		if got := stripPreorderTitle(in); got != want {
			t.Errorf("stripPreorderTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
