package saas

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/httpx"
)

const maxKeyTTL = 10 * 365 * 24 * time.Hour

// CreateAPIKey creates a core/auth API key whose tenant is org (admin or
// owner). Every scope must be in saas.api_key_scopes. The secret is returned
// once.
func (k *Kit) CreateAPIKey(ctx context.Context, user, org, name string, scopes []string, ttl time.Duration) (auth.APIKey, string, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return auth.APIKey{}, "", httpx.BadRequest("name must be 1-100 bytes without control characters")
	}
	if len(scopes) == 0 {
		return auth.APIKey{}, "", httpx.BadRequest("at least one scope is required")
	}
	var clean []string
	for _, s := range scopes {
		if !slices.Contains(k.Cfg.APIKeyScopes, s) {
			return auth.APIKey{}, "", httpx.NewError(http.StatusForbidden, "scope_not_allowed", "scope "+quote(s)+" is not in saas.api_key_scopes")
		}
		if !slices.Contains(clean, s) {
			clean = append(clean, s)
		}
	}
	if ttl < 0 || ttl > maxKeyTTL {
		return auth.APIKey{}, "", httpx.BadRequest("ttl must be within [0, 10 years] (0 = no expiry)")
	}
	var key auth.APIKey
	var secret string
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		var err error
		if key, secret, err = k.Keys.CreateTx(ctx, tx, org, name, clean, ttl); err != nil {
			return err
		}
		return audit(ctx, tx, org, userActor(user), "api_key.created", key.ID, map[string]any{"name": name, "scopes": clean}, now)
	})
	return key, secret, err
}

func quote(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return `"` + strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' {
			return '?'
		}
		return r
	}, s) + `"`
}

// APIKeys lists the org's API keys, newest first, including revoked ones
// (admin or owner). Keys created for the org tenant elsewhere (CLI) are
// included: they are the org's keys.
func (k *Kit) APIKeys(ctx context.Context, user, org string) ([]auth.APIKey, error) {
	if _, err := require(ctx, k.DB.Read, org, user, RoleAdmin); err != nil {
		return nil, err
	}
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT id,tenant_id,name,scopes,created_at,expires_at,revoked_at FROM api_keys
		WHERE tenant_id=? ORDER BY created_at DESC, id LIMIT ?`, org, maxListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []auth.APIKey{}
	for rows.Next() {
		var a auth.APIKey
		var scopes string
		if err := rows.Scan(&a.ID, &a.TenantID, &a.Name, &scopes, &a.CreatedAt, &a.ExpiresAt, &a.RevokedAt); err != nil {
			return nil, err
		}
		a.Scopes = strings.Fields(scopes)
		out = append(out, a)
	}
	return out, rows.Err()
}

// RevokeAPIKey revokes one of the org's keys (admin or owner); it takes
// effect immediately (keys are verified against the database).
func (k *Kit) RevokeAPIKey(ctx context.Context, user, org, id string) error {
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE api_keys SET revoked_at=? WHERE id=? AND tenant_id=? AND revoked_at IS NULL`, now, id, org)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return httpx.NotFound("active api key not found")
		}
		return audit(ctx, tx, org, userActor(user), "api_key.revoked", id, nil, now)
	})
}
