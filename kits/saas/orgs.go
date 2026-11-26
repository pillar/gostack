package saas

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/pillar/gostack/adapters/store"
	"github.com/pillar/gostack/core/auth"
	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/modules/webauth"
)

// Org is an organization (tenant). Role is the caller's role.
type Org struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	CreatedBy string `json:"created_by"`
	CreatedAt int64  `json:"created_at"`
	Role      string `json:"role,omitempty"`
}

// Member is a membership with the user's email.
type Member struct {
	UserID    string `json:"user_id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	CreatedAt int64  `json:"created_at"`
}

// Invite is a pending or finished invitation (never includes the token).
type Invite struct {
	ID         string `json:"id"`
	OrgID      string `json:"org_id"`
	Email      string `json:"email"`
	Role       string `json:"role"`
	Status     string `json:"status"` // pending | accepted | revoked | expired
	ExpiresAt  int64  `json:"expires_at"`
	AcceptedAt *int64 `json:"accepted_at,omitempty"`
	AcceptedBy string `json:"accepted_by,omitempty"`
	RevokedAt  *int64 `json:"revoked_at,omitempty"`
	CreatedBy  string `json:"created_by"`
	CreatedAt  int64  `json:"created_at"`
}

const invitePrefix = "gsi_"

func validName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxName || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validSlug: 3-64 chars of [a-z0-9-], not starting or ending with '-'.
func validSlug(s string) bool {
	if len(s) < 3 || len(s) > 64 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// CreateOrg creates an organization with user as its owner.
func (k *Kit) CreateOrg(ctx context.Context, user, name, slug string) (Org, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return Org{}, httpx.BadRequest("name must be 1-100 bytes without control characters")
	}
	if !validSlug(slug) {
		return Org{}, httpx.BadRequest("slug must be 3-64 chars of [a-z0-9-], not starting or ending with -")
	}
	o := Org{ID: httpx.RandomID("org_"), Name: name, Slug: slug, CreatedBy: user, Role: RoleOwner}
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		now := k.now().UnixMilli()
		o.CreatedAt = now
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saas_orgs WHERE created_by=?`, user).Scan(&n); err != nil {
			return err
		}
		if n >= k.Cfg.MaxOrgsPerUser {
			return httpx.Conflict("org_limit", "organization limit per user reached")
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saas_orgs WHERE slug=?`, slug).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return httpx.Conflict("slug_taken", "slug is already used")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO saas_orgs(id,name,slug,created_by,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
			o.ID, name, slug, user, now, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO saas_memberships(org_id,user_id,role,created_at,updated_at) VALUES(?,?,?,?,?)`,
			o.ID, user, RoleOwner, now, now); err != nil {
			return err
		}
		return audit(ctx, tx, o.ID, userActor(user), "org.created", o.ID, map[string]any{"name": name, "slug": slug}, now)
	})
	if store.IsUniqueViolation(err) {
		return Org{}, httpx.Conflict("slug_taken", "slug is already used")
	}
	return o, err
}

// Orgs lists the organizations user belongs to.
func (k *Kit) Orgs(ctx context.Context, user string) ([]Org, error) {
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT o.id,o.name,o.slug,o.created_by,o.created_at,m.role
		FROM saas_memberships m JOIN saas_orgs o ON o.id=m.org_id WHERE m.user_id=? ORDER BY o.created_at, o.id LIMIT ?`, user, maxListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Org{}
	for rows.Next() {
		var o Org
		if err := rows.Scan(&o.ID, &o.Name, &o.Slug, &o.CreatedBy, &o.CreatedAt, &o.Role); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// Org returns an organization the user belongs to (404 otherwise).
func (k *Kit) Org(ctx context.Context, user, org string) (Org, error) {
	o := Org{ID: org}
	err := k.DB.Read.QueryRowContext(ctx, `SELECT o.name,o.slug,o.created_by,o.created_at,m.role
		FROM saas_memberships m JOIN saas_orgs o ON o.id=m.org_id WHERE m.org_id=? AND m.user_id=?`, org, user).
		Scan(&o.Name, &o.Slug, &o.CreatedBy, &o.CreatedAt, &o.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return Org{}, errOrgNotFound()
	}
	return o, err
}

// RenameOrg changes the display name (admin or owner).
func (k *Kit) RenameOrg(ctx context.Context, user, org, name string) (Org, error) {
	name = strings.TrimSpace(name)
	if !validName(name) {
		return Org{}, httpx.BadRequest("name must be 1-100 bytes without control characters")
	}
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE saas_orgs SET name=? WHERE id=?`, name, org); err != nil {
			return err
		}
		return audit(ctx, tx, org, userActor(user), "org.renamed", org, map[string]any{"name": name}, now)
	})
	if err != nil {
		return Org{}, err
	}
	return k.Org(ctx, user, org)
}

// Members lists an org's members (any member).
func (k *Kit) Members(ctx context.Context, user, org string) ([]Member, error) {
	if _, err := roleOf(ctx, k.DB.Read, org, user); err != nil {
		return nil, err
	}
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT m.user_id, COALESCE(u.email,''), m.role, m.created_at
		FROM saas_memberships m LEFT JOIN web_users u ON u.id=m.user_id WHERE m.org_id=? ORDER BY m.created_at, m.user_id LIMIT ?`, org, maxListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func owners(ctx context.Context, tx *sql.Tx, org string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saas_memberships WHERE org_id=? AND role=?`, org, RoleOwner).Scan(&n)
	return n, err
}

func errLastOwner() error {
	return httpx.Conflict("last_owner", "an organization must keep at least one owner")
}

// SetRole changes a member's role. Admins manage admins and members; only an
// owner grants owner or changes an owner; the last owner cannot be demoted.
func (k *Kit) SetRole(ctx context.Context, user, org, target, role string) (Member, error) {
	if !validRole(role) {
		return Member{}, httpx.BadRequest("role must be owner, admin or member")
	}
	var m Member
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		mine, err := require(ctx, tx, org, user, RoleAdmin)
		if err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		cur, err := memberRole(ctx, tx, org, target)
		if err != nil {
			return err
		}
		if cur == "" {
			return httpx.NotFound("member not found")
		}
		if (cur == RoleOwner || role == RoleOwner) && mine != RoleOwner {
			return httpx.Forbidden("only an owner can grant or change the owner role")
		}
		if cur == RoleOwner && role != RoleOwner {
			n, err := owners(ctx, tx, org)
			if err != nil {
				return err
			}
			if n <= 1 {
				return errLastOwner()
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE saas_memberships SET role=?, updated_at=? WHERE org_id=? AND user_id=?`, role, now, org, target); err != nil {
			return err
		}
		m = Member{UserID: target, Role: role}
		if err := tx.QueryRowContext(ctx, `SELECT m.created_at, COALESCE(u.email,'') FROM saas_memberships m LEFT JOIN web_users u ON u.id=m.user_id
			WHERE m.org_id=? AND m.user_id=?`, org, target).Scan(&m.CreatedAt, &m.Email); err != nil {
			return err
		}
		if err := audit(ctx, tx, org, userActor(user), "member.role_changed", target, map[string]any{"from": cur, "to": role}, now); err != nil {
			return err
		}
		return revokeInvitesBeyond(ctx, tx, org, target, role, userActor(user), now)
	})
	return m, err
}

// RemoveMember removes target from org. A member may remove themselves
// (leave); otherwise admin or owner is required and only an owner removes an
// owner. The last owner cannot leave or be removed.
func (k *Kit) RemoveMember(ctx context.Context, user, org, target string) error {
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		min := RoleAdmin
		if target == user {
			min = RoleMember
		}
		mine, err := require(ctx, tx, org, user, min)
		if err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		cur, err := memberRole(ctx, tx, org, target)
		if err != nil {
			return err
		}
		if cur == "" {
			return httpx.NotFound("member not found")
		}
		if cur == RoleOwner && target != user && mine != RoleOwner {
			return httpx.Forbidden("only an owner can remove an owner")
		}
		if cur == RoleOwner {
			n, err := owners(ctx, tx, org)
			if err != nil {
				return err
			}
			if n <= 1 {
				return errLastOwner()
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM saas_memberships WHERE org_id=? AND user_id=?`, org, target); err != nil {
			return err
		}
		if err := revokeInvitesBeyond(ctx, tx, org, target, "", userActor(user), now); err != nil {
			return err
		}
		action := "member.removed"
		if target == user {
			action = "member.left"
		}
		return audit(ctx, tx, org, userActor(user), action, target, map[string]any{"role": cur}, now)
	})
}

// mayGrant reports whether a member with role can create or keep an invite
// for invited (admin+ for member/admin invites, owner for owner invites).
func mayGrant(role, invited string) bool {
	if invited == RoleOwner {
		return role == RoleOwner
	}
	return rank(role) >= rank(RoleAdmin)
}

// revokeInvitesBeyond revokes the pending invites created by creator that
// their new role (""= removed) can no longer grant, and audits each.
func revokeInvitesBeyond(ctx context.Context, tx *sql.Tx, org, creator, role, actor string, now int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, role FROM saas_invites WHERE org_id=? AND created_by=? AND accepted_at IS NULL AND revoked_at IS NULL ORDER BY id`, org, creator)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id, invited string
		if err := rows.Scan(&id, &invited); err != nil {
			rows.Close()
			return err
		}
		if !mayGrant(role, invited) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE saas_invites SET revoked_at=? WHERE id=?`, now, id); err != nil {
			return err
		}
		if err := audit(ctx, tx, org, actor, "invite.revoked", id, map[string]any{"reason": "creator_role_changed", "creator": creator}, now); err != nil {
			return err
		}
	}
	return nil
}

const inviteCols = `id,org_id,email,role,expires_at,accepted_at,accepted_by,revoked_at,created_by,created_at`

func scanInvite(row interface{ Scan(...any) error }, now int64) (Invite, error) {
	var v Invite
	err := row.Scan(&v.ID, &v.OrgID, &v.Email, &v.Role, &v.ExpiresAt, &v.AcceptedAt, &v.AcceptedBy, &v.RevokedAt, &v.CreatedBy, &v.CreatedAt)
	switch {
	case v.AcceptedAt != nil:
		v.Status = "accepted"
	case v.RevokedAt != nil:
		v.Status = "revoked"
	case v.ExpiresAt <= now:
		v.Status = "expired"
	default:
		v.Status = "pending"
	}
	return v, err
}

// CreateInvite invites email to org with role (admin or owner; an owner
// invite needs an owner). The plaintext token is returned once; OnInvite is
// called after commit.
func (k *Kit) CreateInvite(ctx context.Context, user, org, email, role string) (Invite, string, error) {
	addr, ok := webauth.NormalizeEmail(email)
	if !ok {
		return Invite{}, "", httpx.NewError(http.StatusBadRequest, "invalid_email", "invalid email address")
	}
	if !validRole(role) {
		return Invite{}, "", httpx.BadRequest("role must be owner, admin or member")
	}
	token := auth.NewSecret(invitePrefix)
	inv := Invite{ID: httpx.RandomID("inv_"), OrgID: org, Email: addr, Role: role, Status: "pending", CreatedBy: user}
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		mine, err := require(ctx, tx, org, user, RoleAdmin)
		if err != nil {
			return err
		}
		if role == RoleOwner && mine != RoleOwner {
			return httpx.Forbidden("only an owner can invite an owner")
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saas_memberships m JOIN web_users u ON u.id=m.user_id WHERE m.org_id=? AND u.email=?`,
			org, addr).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return httpx.Conflict("already_member", "a user with this email is already a member")
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saas_invites WHERE org_id=? AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at>?`,
			org, now).Scan(&n); err != nil {
			return err
		}
		if n >= maxPendingInvites {
			return httpx.Conflict("invite_limit", "too many pending invites")
		}
		inv.CreatedAt, inv.ExpiresAt = now, now+k.Cfg.InviteTTL.Milliseconds()
		if _, err := tx.ExecContext(ctx, `INSERT INTO saas_invites(id,org_id,email,role,token_hash,expires_at,created_by,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			inv.ID, org, addr, role, auth.Hash(token), inv.ExpiresAt, user, now); err != nil {
			return err
		}
		return audit(ctx, tx, org, userActor(user), "invite.created", inv.ID, map[string]any{"email": addr, "role": role}, now)
	})
	if err != nil {
		return Invite{}, "", err
	}
	if k.OnInvite != nil {
		if err := k.OnInvite(ctx, inv, token); err != nil {
			k.log().Warn("saas: invite hook failed", "org", org, "invite", inv.ID, "err", err)
		}
	}
	return inv, token, nil
}

// Invites lists an org's invites, newest first (admin or owner).
func (k *Kit) Invites(ctx context.Context, user, org string) ([]Invite, error) {
	if _, err := require(ctx, k.DB.Read, org, user, RoleAdmin); err != nil {
		return nil, err
	}
	rows, err := k.DB.Read.QueryContext(ctx, `SELECT `+inviteCols+` FROM saas_invites WHERE org_id=? ORDER BY created_at DESC, id LIMIT ?`, org, maxListed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := k.now().UnixMilli()
	out := []Invite{}
	for rows.Next() {
		v, err := scanInvite(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// RevokeInvite revokes a pending invite (admin or owner).
func (k *Kit) RevokeInvite(ctx context.Context, user, org, id string) error {
	return k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := require(ctx, tx, org, user, RoleAdmin); err != nil {
			return err
		}
		now := k.now().UnixMilli()
		if err := touchOrg(ctx, tx, org, now); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE saas_invites SET revoked_at=? WHERE org_id=? AND id=? AND accepted_at IS NULL AND revoked_at IS NULL`, now, org, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return httpx.NotFound("pending invite not found")
		}
		return audit(ctx, tx, org, userActor(user), "invite.revoked", id, nil, now)
	})
}

// AcceptInvite joins the invite's org as the logged-in user. email is the
// session's (normalized) account email and must equal the invited address.
func (k *Kit) AcceptInvite(ctx context.Context, user, email, token string) (Org, error) {
	if !strings.HasPrefix(token, invitePrefix) {
		return Org{}, httpx.NotFound("invite not found")
	}
	addr, _ := webauth.NormalizeEmail(email)
	var org string
	err := k.DB.WriteTx(ctx, func(tx *sql.Tx) error {
		now := k.now().UnixMilli()
		v, err := scanInvite(tx.QueryRowContext(ctx, `SELECT `+inviteCols+` FROM saas_invites WHERE token_hash=?`, auth.Hash(token)), now)
		if errors.Is(err, sql.ErrNoRows) {
			return httpx.NotFound("invite not found")
		}
		if err != nil {
			return err
		}
		switch v.Status {
		case "accepted":
			return httpx.Conflict("invite_used", "invite was already accepted")
		case "revoked":
			return httpx.Conflict("invite_revoked", "invite was revoked")
		case "expired":
			return httpx.Conflict("invite_expired", "invite has expired")
		}
		if addr == "" || addr != v.Email {
			return httpx.NewError(http.StatusForbidden, "invite_email_mismatch", "invite was sent to a different email address")
		}
		if r, err := memberRole(ctx, tx, v.OrgID, user); err != nil {
			return err
		} else if r != "" {
			return httpx.Conflict("already_member", "already a member of this organization")
		}
		// The inviter must still be able to grant the role (invites of
		// demoted/removed members are revoked, this also covers older rows).
		if r, err := memberRole(ctx, tx, v.OrgID, v.CreatedBy); err != nil {
			return err
		} else if !mayGrant(r, v.Role) {
			return httpx.Conflict("invite_revoked", "invite is no longer valid: its creator can no longer grant this role")
		}
		if err := touchOrg(ctx, tx, v.OrgID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE saas_invites SET accepted_at=?, accepted_by=? WHERE id=?`, now, user, v.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO saas_memberships(org_id,user_id,role,created_at,updated_at) VALUES(?,?,?,?,?)`,
			v.OrgID, user, v.Role, now, now); err != nil {
			return err
		}
		org = v.OrgID
		return audit(ctx, tx, v.OrgID, userActor(user), "member.joined", user, map[string]any{"invite": v.ID, "role": v.Role}, now)
	})
	if err != nil {
		return Org{}, err
	}
	return k.Org(ctx, user, org)
}
