// Package saas is SaaSKit: multi-tenant building blocks on top of
// modules/webauth (users, cookie sessions, CSRF) and modules/billing
// (prepaid balances).
//
//   - Organizations are tenants: the org id is the tenant id used by billing,
//     API keys and other kits. Users (webauth) join orgs as owner, admin or
//     member; an org always keeps at least one owner (checked in the write
//     transaction).
//   - Invites carry a single-use token (shown once, only its hash stored) that
//     a logged-in user whose email matches can accept before it expires.
//   - Org-scoped API keys (core/auth) with scopes limited to
//     saas.api_key_scopes.
//   - Plans from configuration; one current subscription per org, charged
//     against the org's billing balance by renewal jobs (modules/jobs) with
//     idempotency keys saas-sub:<subscription>:<period>, so a repeated job never
//     charges twice. Entitlements follow the current plan.
//   - An append-only audit log per org (DB triggers).
//
// Not provided: a payment channel (Stripe etc.), proration, an admin UI,
// email delivery (see Kit.OnInvite), SSO/SAML. See docs/api/saas.md.
package saas

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/config"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/modules/billing"
	"github.com/pillar/gostack/modules/jobs"
	"github.com/pillar/gostack/modules/webauth"
)

// Roles, highest first.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// JobRenew is the job type of subscription renewals and payment retries.
const JobRenew = "saas.renew"

const (
	maxBody           = 16 << 10
	maxName           = 100
	maxPendingInvites = 500
	maxListed         = 500
)

// Kit is SaaSKit. Set the fields, then call Routes and register JobHandlers.
type Kit struct {
	DB      *store.DB
	Jobs    *jobs.Queue
	Keys    auth.APIKeys
	Billing *billing.Service
	WebAuth *webauth.Module
	Cfg     config.SaaSConfig
	Now     func() time.Time
	Log     *slog.Logger
	// OnInvite, when set, is called after an invite is committed (outside the
	// transaction) with the plaintext token, e.g. to email an accept link.
	// Its error is logged; the invite stays valid and the token is still
	// returned to the caller once.
	OnInvite func(ctx context.Context, inv Invite, token string) error
}

func (k *Kit) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k *Kit) log() *slog.Logger {
	if k.Log != nil {
		return k.Log
	}
	return slog.Default()
}

// JobHandlers returns the queue handlers of the kit.
func (k *Kit) JobHandlers() map[string]jobs.Handler {
	return map[string]jobs.Handler{JobRenew: k.handleRenew}
}

func rank(role string) int {
	switch role {
	case RoleOwner:
		return 3
	case RoleAdmin:
		return 2
	case RoleMember:
		return 1
	}
	return 0
}

func validRole(r string) bool { return rank(r) > 0 }

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func errOrgNotFound() error { return httpx.NotFound("organization not found") }

// roleOf returns the caller's role; non-members get 404 so org ids do not leak.
func roleOf(ctx context.Context, q querier, org, user string) (string, error) {
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM saas_memberships WHERE org_id=? AND user_id=?`, org, user).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errOrgNotFound()
	}
	return role, err
}

// memberRole returns target's role, or "" when target is not a member.
func memberRole(ctx context.Context, q querier, org, target string) (string, error) {
	var role string
	err := q.QueryRowContext(ctx, `SELECT role FROM saas_memberships WHERE org_id=? AND user_id=?`, org, target).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// require checks that user is a member of org with at least role min.
func require(ctx context.Context, q querier, org, user, min string) (string, error) {
	role, err := roleOf(ctx, q, org, user)
	if err != nil {
		return "", err
	}
	if rank(role) < rank(min) {
		return role, httpx.Forbidden("requires role " + min + " or higher")
	}
	return role, nil
}

// touchOrg bumps the org version: every membership/subscription change does
// it first, so concurrent changes of one org conflict on that row
// (PostgreSQL) instead of relying on predicate checks alone.
func touchOrg(ctx context.Context, tx *sql.Tx, org string, now int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE saas_orgs SET version=version+1, updated_at=? WHERE id=?`, now, org)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errOrgNotFound()
	}
	return nil
}

// AuditEntry is one org audit log record.
type AuditEntry struct {
	Seq       int64           `json:"seq"`
	Actor     string          `json:"actor"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Detail    json.RawMessage `json:"detail"`
	CreatedAt int64           `json:"created_at"`
}

// audit appends an entry (after touchOrg in the same transaction).
func audit(ctx context.Context, tx *sql.Tx, org, actor, action, target string, detail any, now int64) error {
	if detail == nil {
		detail = map[string]any{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO saas_audit(org_id,seq,actor,action,target,detail,created_at)
		VALUES(?,(SELECT COALESCE(MAX(a.seq),0)+1 FROM saas_audit a WHERE a.org_id=?),?,?,?,?,?)`,
		org, org, actor, action, target, string(b), now)
	return err
}

func userActor(user string) string { return "user:" + user }

// Audit lists an org's audit log, newest first (admin or owner). before > 0
// returns entries with seq < before.
func (k *Kit) Audit(ctx context.Context, user, org string, before int64, limit int) ([]AuditEntry, error) {
	if _, err := require(ctx, k.DB.Read, org, user, RoleAdmin); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT seq,actor,action,target,detail,created_at FROM saas_audit
		WHERE org_id=? AND seq<? ORDER BY seq DESC LIMIT ?`, org, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var d string
		if err := rows.Scan(&e.Seq, &e.Actor, &e.Action, &e.Target, &d, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Detail = json.RawMessage(d)
		out = append(out, e)
	}
	return out, rows.Err()
}

// mapErr turns a full write queue into 503.
func mapErr(err error) error {
	if errors.Is(err, store.ErrOverloaded) {
		return httpx.Overloaded("write queue full")
	}
	return err
}

func writeOK(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, status, v)
	return nil
}
