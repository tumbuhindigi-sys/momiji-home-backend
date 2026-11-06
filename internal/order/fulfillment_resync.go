package order

import "context"

// FulfillmentSyncResult summarizes an admin "Sync from Shopify" run for one order.
type FulfillmentSyncResult struct {
	Created            int `json:"created"`
	Updated            int `json:"updated"`
	Skipped            int `json:"skipped"`
	UnmatchedLines     int `json:"unmatched_lines"`
	BalanceLinesLinked int `json:"balance_lines_linked"`
}

// FulfillmentResyncer pulls every fulfillment of an order from Shopify and records the
// ones the app is missing. Implemented by the webhook service, which owns the matching
// logic, and injected into the order handler from main.
type FulfillmentResyncer interface {
	SyncOrderFulfillments(ctx context.Context, orderID string) (*FulfillmentSyncResult, error)
}
