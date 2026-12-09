package store

import (
	"context"
	"fmt"
	"strings"
)

// UpdateAppSettings reads and writes related settings in one transaction.
// The callback must use the supplied reader to see the transaction's snapshot.
func (s *Store) UpdateAppSettings(
	ctx context.Context,
	update func(read func(key string) (AppSetting, error)) ([]AppSetting, error),
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin app settings update: %w", err)
	}
	defer tx.Rollback()

	values, err := update(func(key string) (AppSetting, error) {
		return appSetting(tx.QueryRowContext(ctx, appSettingSelect+` WHERE key = ?`, strings.TrimSpace(key)))
	})
	if err != nil {
		return err
	}
	for _, value := range values {
		if err := upsertAppSetting(ctx, tx, value); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit app settings update: %w", err)
	}
	return nil
}
