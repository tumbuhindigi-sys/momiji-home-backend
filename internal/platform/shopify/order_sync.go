package shopify

import (
	"context"
	"strings"
)

// OrderReader reads committed orders for the admin "Sync orders" action. It is kept apart
// from Client so the many Client test doubles do not have to grow.
type OrderReader interface {
	// GetOrdersForSync returns the orders it found, keyed by numeric order ID. Orders Shopify
	// no longer has are left out.
	GetOrdersForSync(ctx context.Context, orderIDs []string) (map[string]*OrderSyncSnapshot, error)
}

// OrderSyncSnapshot is an order as Shopify holds it now, after any edits and refunds.
type OrderSyncSnapshot struct {
	ID               string // numeric
	FinancialStatus  string // displayFinancialStatus, e.g. PAID, PARTIALLY_PAID
	Cancelled        bool
	CurrentTotal     float64
	CustomAttributes []AttributeInput
	LineItems        []OrderSyncLine
}

type OrderSyncLine struct {
	ID               string
	Title            string
	VariantID        string // empty for custom line items
	Quantity         int
	CurrentQuantity  int // excludes removed and refunded units
	CustomAttributes []AttributeInput
}

// orderSyncBatchSize keeps each query well under Shopify's per-query cost limit: every
// order asks for up to 50 line items.
const orderSyncBatchSize = 5

func (c *clientImpl) GetOrdersForSync(ctx context.Context, orderIDs []string) (map[string]*OrderSyncSnapshot, error) {
	out := make(map[string]*OrderSyncSnapshot, len(orderIDs))
	for start := 0; start < len(orderIDs); start += orderSyncBatchSize {
		end := start + orderSyncBatchSize
		if end > len(orderIDs) {
			end = len(orderIDs)
		}
		if err := c.fetchOrdersForSync(ctx, orderIDs[start:end], out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *clientImpl) fetchOrdersForSync(ctx context.Context, orderIDs []string, out map[string]*OrderSyncSnapshot) error {
	query := `
		query OrdersForSync($ids: [ID!]!) {
		  nodes(ids: $ids) {
		    ... on Order {
		      id
		      displayFinancialStatus
		      cancelledAt
		      currentTotalPriceSet { shopMoney { amount } }
		      customAttributes { key value }
		      lineItems(first: 50) {
		        nodes { id title quantity currentQuantity variant { id } customAttributes { key value } }
		      }
		    }
		  }
		}`
	ids := make([]string, 0, len(orderIDs))
	for _, id := range orderIDs {
		ids = append(ids, orderGID(strings.TrimSpace(id)))
	}
	var data struct {
		Nodes []*struct {
			ID                     string           `json:"id"`
			DisplayFinancialStatus string           `json:"displayFinancialStatus"`
			CancelledAt            *string          `json:"cancelledAt"`
			CurrentTotalPriceSet   moneyNode        `json:"currentTotalPriceSet"`
			CustomAttributes       []AttributeInput `json:"customAttributes"`
			LineItems              struct {
				Nodes []struct {
					ID              string `json:"id"`
					Title           string `json:"title"`
					Quantity        int    `json:"quantity"`
					CurrentQuantity int    `json:"currentQuantity"`
					Variant         *struct {
						ID string `json:"id"`
					} `json:"variant"`
					CustomAttributes []AttributeInput `json:"customAttributes"`
				} `json:"nodes"`
			} `json:"lineItems"`
		} `json:"nodes"`
	}
	if err := c.runAdminGraphQL(ctx, "orders for sync", query, map[string]interface{}{"ids": ids}, &data); err != nil {
		return err
	}
	for _, node := range data.Nodes {
		// A deleted order comes back as null; an ID of another type as an empty object.
		if node == nil || node.ID == "" {
			continue
		}
		snap := &OrderSyncSnapshot{
			ID:               GIDNumericID(node.ID),
			FinancialStatus:  node.DisplayFinancialStatus,
			Cancelled:        node.CancelledAt != nil && *node.CancelledAt != "",
			CurrentTotal:     node.CurrentTotalPriceSet.value(),
			CustomAttributes: node.CustomAttributes,
		}
		for _, li := range node.LineItems.Nodes {
			line := OrderSyncLine{
				ID:               li.ID,
				Title:            li.Title,
				Quantity:         li.Quantity,
				CurrentQuantity:  li.CurrentQuantity,
				CustomAttributes: li.CustomAttributes,
			}
			if li.Variant != nil {
				line.VariantID = li.Variant.ID
			}
			snap.LineItems = append(snap.LineItems, line)
		}
		out[snap.ID] = snap
	}
	return nil
}

var _ OrderReader = (*clientImpl)(nil)
