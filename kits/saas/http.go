package saas

import (
	"net/http"
	"strconv"
	"time"

	"github.com/pillar/gostack/core/httpx"
	"github.com/pillar/gostack/modules/webauth"
)

// Routes registers /v1/orgs/*. Every route needs a webauth session cookie;
// unsafe methods also need the X-CSRF-Token header and pass the origin check.
// Callers that are not members of {org} get 404.
func (k *Kit) Routes(mux *http.ServeMux) {
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request, s webauth.Session) error) {
		mux.Handle(pattern, k.WebAuth.CORS(k.WebAuth.Require(httpx.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			s, ok := webauth.SessionFrom(r.Context())
			if !ok {
				return httpx.Unauthorized("login required")
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			return mapErr(fn(w, r, s))
		}))))
	}
	h("POST /v1/orgs", k.httpCreateOrg)
	h("GET /v1/orgs", k.httpListOrgs)
	h("POST /v1/orgs/invites/accept", k.httpAcceptInvite)
	h("GET /v1/orgs/{org}", k.httpGetOrg)
	h("PATCH /v1/orgs/{org}", k.httpRenameOrg)
	h("GET /v1/orgs/{org}/members", k.httpMembers)
	h("PATCH /v1/orgs/{org}/members/{user}", k.httpSetRole)
	h("DELETE /v1/orgs/{org}/members/{user}", k.httpRemoveMember)
	h("POST /v1/orgs/{org}/invites", k.httpCreateInvite)
	h("GET /v1/orgs/{org}/invites", k.httpInvites)
	h("DELETE /v1/orgs/{org}/invites/{id}", k.httpRevokeInvite)
	h("POST /v1/orgs/{org}/api-keys", k.httpCreateKey)
	h("GET /v1/orgs/{org}/api-keys", k.httpKeys)
	h("DELETE /v1/orgs/{org}/api-keys/{id}", k.httpRevokeKey)
	h("GET /v1/orgs/{org}/plans", k.httpPlans)
	h("GET /v1/orgs/{org}/subscription", k.httpSubscription)
	h("POST /v1/orgs/{org}/subscription", k.httpSubscribe)
	h("POST /v1/orgs/{org}/subscription/change", k.httpChangePlan)
	h("POST /v1/orgs/{org}/subscription/cancel", k.httpCancel)
	h("POST /v1/orgs/{org}/subscription/resume", k.httpResume)
	h("GET /v1/orgs/{org}/entitlements", k.httpEntitlements)
	h("GET /v1/orgs/{org}/audit", k.httpAudit)
	h("GET /v1/orgs/{org}/billing", k.httpBilling)
	preflight := k.WebAuth.CORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.Handle("OPTIONS /v1/orgs", preflight) // without this, the subtree pattern 307-redirects /v1/orgs
	mux.Handle("OPTIONS /v1/orgs/", preflight)
}

func (k *Kit) httpCreateOrg(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	o, err := k.CreateOrg(r.Context(), s.UserID, in.Name, in.Slug)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusCreated, o)
}

func (k *Kit) httpListOrgs(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	out, err := k.Orgs(r.Context(), s.UserID)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"orgs": out})
}

func (k *Kit) httpGetOrg(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	o, err := k.Org(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, o)
}

func (k *Kit) httpRenameOrg(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in struct {
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	o, err := k.RenameOrg(r.Context(), s.UserID, r.PathValue("org"), in.Name)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, o)
}

func (k *Kit) httpMembers(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	out, err := k.Members(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"members": out})
}

func (k *Kit) httpSetRole(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in struct {
		Role string `json:"role"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	m, err := k.SetRole(r.Context(), s.UserID, r.PathValue("org"), r.PathValue("user"), in.Role)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, m)
}

func (k *Kit) httpRemoveMember(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	if err := k.RemoveMember(r.Context(), s.UserID, r.PathValue("org"), r.PathValue("user")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (k *Kit) httpCreateInvite(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	if in.Role == "" {
		in.Role = RoleMember
	}
	inv, token, err := k.CreateInvite(r.Context(), s.UserID, r.PathValue("org"), in.Email, in.Role)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusCreated, map[string]any{"invite": inv, "token": token})
}

func (k *Kit) httpInvites(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	out, err := k.Invites(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"invites": out})
}

func (k *Kit) httpRevokeInvite(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	if err := k.RevokeInvite(r.Context(), s.UserID, r.PathValue("org"), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (k *Kit) httpAcceptInvite(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in struct {
		Token string `json:"token"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	o, err := k.AcceptInvite(r.Context(), s.UserID, s.Email, in.Token)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, o)
}

func (k *Kit) httpCreateKey(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in struct {
		Name       string   `json:"name"`
		Scopes     []string `json:"scopes"`
		TTLSeconds int64    `json:"ttl_seconds"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	if in.TTLSeconds < 0 || in.TTLSeconds > int64(maxKeyTTL/time.Second) {
		return httpx.BadRequest("ttl_seconds must be within [0, 10 years]")
	}
	key, secret, err := k.CreateAPIKey(r.Context(), s.UserID, r.PathValue("org"), in.Name, in.Scopes, time.Duration(in.TTLSeconds)*time.Second)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusCreated, map[string]any{"key": key, "secret": secret})
}

func (k *Kit) httpKeys(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	out, err := k.APIKeys(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"api_keys": out})
}

func (k *Kit) httpRevokeKey(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	if err := k.RevokeAPIKey(r.Context(), s.UserID, r.PathValue("org"), r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (k *Kit) httpPlans(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	if _, err := roleOf(r.Context(), k.DB.Read, r.PathValue("org"), s.UserID); err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"plans": k.Plans()})
}

func (k *Kit) httpSubscription(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	sub, err := k.Subscription(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, sub)
}

type planReq struct {
	Plan string `json:"plan"`
}

func (k *Kit) httpSubscribe(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in planReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	sub, err := k.Subscribe(r.Context(), s.UserID, r.PathValue("org"), in.Plan)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusCreated, sub)
}

func (k *Kit) httpChangePlan(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	var in planReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		return err
	}
	sub, err := k.ChangePlan(r.Context(), s.UserID, r.PathValue("org"), in.Plan)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, sub)
}

func (k *Kit) httpCancel(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	sub, err := k.Cancel(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, sub)
}

func (k *Kit) httpResume(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	sub, err := k.Resume(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, sub)
}

func (k *Kit) httpEntitlements(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	org := r.PathValue("org")
	if _, err := roleOf(r.Context(), k.DB.Read, org, s.UserID); err != nil {
		return err
	}
	cur, err := k.current(r.Context(), k.DB.Read, org)
	if err != nil {
		return err
	}
	out := map[string]any{"plan_id": "", "state": "", "entitlements": map[string]int64{}}
	if cur != nil {
		out["plan_id"], out["state"] = cur.PlanID, cur.State
		if cur.Plan != nil {
			out["entitlements"] = cur.Plan.Entitlements
		}
	}
	return writeOK(w, http.StatusOK, out)
}

func (k *Kit) httpAudit(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	q := r.URL.Query()
	var before int64
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return httpx.BadRequest("before must be a positive integer")
		}
		before = n
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			return httpx.BadRequest("limit must be within [1,200]")
		}
		limit = n
	}
	out, err := k.Audit(r.Context(), s.UserID, r.PathValue("org"), before, limit)
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"entries": out})
}

func (k *Kit) httpBilling(w http.ResponseWriter, r *http.Request, s webauth.Session) error {
	out, err := k.Balances(r.Context(), s.UserID, r.PathValue("org"))
	if err != nil {
		return err
	}
	return writeOK(w, http.StatusOK, map[string]any{"accounts": out})
}
