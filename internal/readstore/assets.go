package readstore

import "context"

// AssetReader lists the RAMUS assets (ramus_assets_v: display names applied).
type AssetReader interface {
	// Assets is every ramus_assets_v row, ordered by name (nulls last), then asset_id.
	Assets(ctx context.Context) ([]Row, error)
}

func (s *Store) Assets(ctx context.Context) ([]Row, error) {
	return QueryMaps(ctx, s.DB, `SELECT * FROM ramus_assets_v ORDER BY name NULLS LAST, asset_id`)
}

// AssetNames maps asset_id → display name for the assets that have a name.
func AssetNames(rows []Row) map[string]string {
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		id, _ := r["asset_id"].(string)
		if name, ok := r["name"].(string); ok && id != "" {
			out[id] = name
		}
	}
	return out
}
