package order

import (
	"context"

	"gorm.io/gorm"
)

func (s *PostgresStore) ListOrdersForShopifySync(ctx context.Context) ([]Order, error) {
	var orders []Order
	err := s.db.WithContext(ctx).
		Preload("Items").
		Where("shopify_order_id IS NOT NULL AND shopify_order_id <> '' AND aggregate_status <> ?", "cancelled").
		Order("created_at DESC").
		Find(&orders).Error
	return orders, err
}

func (s *PostgresStore) ApplyOrderShopifySync(ctx context.Context, orderID string, upd OrderSyncUpdate) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]interface{}{}
		if upd.TotalPrice != nil {
			updates["total_price"] = *upd.TotalPrice
		}
		if upd.FinancialStatus != nil {
			updates["financial_status"] = *upd.FinancialStatus
		}
		if len(updates) > 0 {
			if err := tx.Model(&Order{}).Where("id = ?", orderID).Updates(updates).Error; err != nil {
				return err
			}
		}
		for itemID, title := range upd.ItemTitles {
			if err := tx.Model(&OrderItem{}).
				Where("id = ? AND order_id = ?", itemID, orderID).
				Update("title", title).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

var _ OrderSyncStore = (*PostgresStore)(nil)
