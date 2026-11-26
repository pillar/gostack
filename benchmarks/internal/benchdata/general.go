package benchdata

import (
	"fmt"
	"strings"
)

// General (non-game) dataset: core billing + webauth, WebKit content and
// orders, AgentKit runs. Shared by gsseed -dataset general, gsload and the
// bench server (cmd/gsapp). All secrets below are derived from the seed and
// therefore NOT secret: use them only against a throwaway benchmark database.
const (
	// WebTenant is the webauth module tenant (users, editor sessions), the
	// WebKit tenant of sites/pages/orders and the AgentKit tenant.
	WebTenant = "default"
	// Workflow is the trivial 3-step AgentKit workflow registered by cmd/gsapp.
	Workflow = "bench.three_steps"
	// EditSite receives the pages created by the editor-write scenario, so the
	// seeded sites (and their sitemaps) keep a fixed size.
	EditSite = "bench-edit"
	Currency = "USD"
	// SeedBalance is the starting balance of every seeded billing account
	// (minor units); load never drives it to zero.
	SeedBalance = int64(1_000_000_000_000)
	// PageBodyBytes is the body size of seeded pages.
	PageBodyBytes = 2 << 10
)

// GeneralSize is the shape of the general dataset (gsseed and gsload must agree).
type GeneralSize struct {
	Tenants  int // billing tenants, one API key each (scope billing)
	Accounts int // billing accounts per tenant
	Users    int // webauth users (all editors of WebTenant, one seeded session each)
	Sites    int // WebKit sites of WebTenant
	Pages    int // published pages per site
	Orders   int // billing accounts of WebTenant used to pay orders
}

// DefaultGeneral: 10 tenants x 1000 accounts, 1000 users, 10 sites x 1000 pages.
var DefaultGeneral = GeneralSize{Tenants: 10, Accounts: 1000, Users: 1000, Sites: 10, Pages: 1000, Orders: 1000}

// BillingTenant is billing tenant t.
func BillingTenant(t int) string { return fmt.Sprintf("bt%03d", t) }

// AccountID is billing account a of a tenant.
func AccountID(a int) string { return fmt.Sprintf("acct%05d", a) }

// CustomerAccount is billing account c of WebTenant used to pay orders.
func CustomerAccount(c int) string { return fmt.Sprintf("cust%05d", c) }

// APIKey is the API key of a tenant (scopes billing web agent).
func APIKey(seed uint64, tenant string) string { return fmt.Sprintf("gsk_bench-%d-%s", seed, tenant) }

// UserEmail is webauth user u.
func UserEmail(u int) string { return fmt.Sprintf("user%05d@bench.example", u) }

// UserID is the id of webauth user u.
func UserID(u int) string { return fmt.Sprintf("usr_bench%05d", u) }

// Password is the password of every seeded user.
func Password(seed uint64) string { return fmt.Sprintf("bench-password-%d", seed) }

// WebSession is the seeded session cookie token of user u (webauth prefix gws_).
func WebSession(seed uint64, u int) string { return fmt.Sprintf("gws_bench-%d-%05d", seed, u) }

// CSRF is the CSRF token of user u's seeded session.
func CSRF(seed uint64, u int) string { return fmt.Sprintf("csrf-bench-%d-%05d", seed, u) }

// SiteID is seeded site s.
func SiteID(s int) string { return fmt.Sprintf("site-%02d", s) }

// Slug is page p of a seeded site.
func Slug(p int) string { return fmt.Sprintf("articles/a-%05d", p) }

// PageBody is the deterministic body of page p of site s.
func PageBody(seed uint64, s, p int) string {
	head := fmt.Sprintf("<h1>Article %d of %s</h1><p>", p, SiteID(s))
	var b strings.Builder
	b.Grow(PageBodyBytes)
	b.WriteString(head)
	x := seed ^ uint64(s)<<32 ^ uint64(p)*0x9E3779B97F4A7C15
	words := []string{"gostack ", "sqlite ", "backend ", "latency ", "budget ", "page ", "content ", "publish "}
	for b.Len() < PageBodyBytes-4 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		w := words[x%uint64(len(words))]
		if b.Len()+len(w) > PageBodyBytes-4 {
			break
		}
		b.WriteString(w)
	}
	b.WriteString("</p>")
	return b.String()
}
