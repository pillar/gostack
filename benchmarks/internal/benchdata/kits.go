package benchdata

import "fmt"

// MaaS suite (kits: [maas]): tenants with a maas-scoped API key and a
// prepaid maas-USD account; models served by the fake upstream cmd/gsupstream.
const (
	MaasChatModel   = "bench-chat"   // gsupstream profile "fixed", non-stream
	MaasStreamModel = "bench-stream" // gsupstream profile "fixed", stream
	MaasLongModel   = "bench-long"   // gsupstream profile "long" (concurrent-stream memory test)
	// Default upstream behaviour (gsupstream flags). gsload derives the
	// configured upstream time of a request from the same values.
	UpstreamLatencyMs        = 50  // non-stream: delay before the response
	UpstreamChunks           = 20  // stream: content chunks
	UpstreamChunkIntervalMs  = 50  // stream: delay before each chunk
	UpstreamLongChunks       = 600 // long stream: chunks
	UpstreamLongIntervalMs   = 100 // long stream: delay before each chunk (60 s per stream)
	UpstreamPromptTokens     = 50
	UpstreamCompletionTokens = 200
	UpstreamContentBytes     = 1024 // non-stream message content / total stream content
)

// MaasTenant is MaaS tenant t (its key has scope maas only).
func MaasTenant(t int) string { return fmt.Sprintf("mt%03d", t) }

// SaaSSize is the SaaS dataset (kits: [saas]). Users 0..Orgs-1 own org i;
// Pool users follow (seeded members and invitees); Renewals further users own
// one org each whose subscription (plan SaaSRenewPlan) is due at server start.
type SaaSSize struct {
	Orgs     int
	Pool     int
	Renewals int
}

// DefaultSaaS: 1000 orgs (owner + 4 members each), 2000 pool users, 2000 due renewals.
var DefaultSaaS = SaaSSize{Orgs: 1000, Pool: 2000, Renewals: 2000}

const (
	SaaSReadPlan    = "pro"
	SaaSRenewPlan   = "bench-renew"
	SaaSSeedMembers = 4 // seeded members per org besides the owner
)

// Member is the user index of seeded member k (0..SaaSSeedMembers-1) of org i.
func (s SaaSSize) Member(i, k int) int { return s.Orgs + (i*SaaSSeedMembers+k)%s.Pool }

// Invitee is the (org, user) of the n-th invite of the run sequence; never a
// seeded member and never repeated while n/Orgs < Pool-SaaSSeedMembers.
func (s SaaSSize) Invitee(n int64) (org, user int) {
	org = int(n % int64(s.Orgs))
	round := int(n / int64(s.Orgs))
	return org, s.Orgs + (org*SaaSSeedMembers+SaaSSeedMembers+round)%s.Pool
}

// Users is the number of webauth users of the SaaS dataset.
func (s SaaSSize) Users() int { return s.Orgs + s.Pool + s.Renewals }
