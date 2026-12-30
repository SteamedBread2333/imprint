package imprint

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/SteamedBread2333/imprint/internal/privacy"
)

// maxDuplicateCandidates caps the rules listed in one rejection or advisory.
const maxDuplicateCandidates = 3

type guardedText struct {
	field string
	text  string
}

func checkSensitiveText(values ...guardedText) error {
	for _, value := range values {
		finding := privacy.CheckText(value.text)
		if finding != nil && privacy.ShouldBlock(value.field, finding.Kind) {
			return &WriteGuardError{
				Code:    "privacy_rejected",
				Message: "write rejected because it may contain sensitive data",
				Field:   value.field,
				Kind:    finding.Kind,
			}
		}
	}
	return nil
}

func (v *Vault) checkSourcePaths(sources []DocRef) error {
	root, _ := FindProjectRootFromVault(v.Dir)
	for _, source := range sources {
		if finding := privacy.CheckSourcePath(root, source.Path); finding != nil {
			return &WriteGuardError{
				Code:    "privacy_rejected",
				Message: "source path is not allowed",
				Field:   "sources.path",
				Kind:    finding.Kind,
			}
		}
	}
	return nil
}

// sameClaim reports whether two claims are the same text, ignoring case and
// surrounding whitespace. Word order and wording differences are left to the
// semantic gate.
func sameClaim(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// exactDuplicates returns active rules with the same claim text and at least
// one shared scope tag. It needs no embedder, so it holds when the sidecar is
// down. Unrelated scopes may carry the same wording.
func (v *Vault) exactDuplicates(claim string, scope []string) ([]DuplicateCandidate, error) {
	records, err := v.store.ActiveCandidates(nil, 0)
	if err != nil {
		return nil, err
	}
	var out []DuplicateCandidate
	for _, rec := range records {
		if sameClaim(claim, rec.Claim) && scopesOverlap(scope, rec.Scope) {
			out = append(out, DuplicateCandidate{ID: rec.ID, Score: 1, Claim: rec.Claim})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > maxDuplicateCandidates {
		out = out[:maxDuplicateCandidates]
	}
	return out, nil
}

// MergeEmbedDuplicates adds semantic near-neighbours to the lexical duplicate
// candidates. It returns either:
//   - a WriteGuardError when a semantic duplicate is confident enough to reject
//     the write, or
//   - nil with advisory candidates when cosine is high but relate contradiction is high,
//     because cosine cannot see negation ("never", "instead of") and antonym
//     pairs score as high as true restatements.
//
// When the embedder is absent, unreachable, or errors, the lexical candidates
// pass through unchanged — this path must never block a write.
func (v *Vault) MergeEmbedDuplicates(claim string, lexical []DuplicateCandidate) ([]DuplicateCandidate, []DuplicateCandidate, error) {
	trace := newTraceID()
	q, ok := v.embedClaim(claim, trace)
	return v.mergeEmbedDuplicatesVec(claim, q, ok, lexical, trace)
}

// MergeEmbedDuplicatesVec is MergeEmbedDuplicates with the query vector
// already computed, so a write path that also stores the vector embeds the
// claim exactly once. ok=false (no embedder / sidecar down / timeout) passes
// the lexical candidates through unchanged.
func (v *Vault) MergeEmbedDuplicatesVec(claim string, query []float32, ok bool, lexical []DuplicateCandidate) ([]DuplicateCandidate, []DuplicateCandidate, error) {
	return v.mergeEmbedDuplicatesVec(claim, query, ok, lexical, newTraceID())
}

// mergeEmbedDuplicatesVec is the traced core of the semantic duplicate gate.
//
// The comparison is O(N) over every active+dormant rule vector — fine for a
// personal or project vault (thousands of rules), but document the ceiling:
// beyond that, move this to an ANN index (e.g. sqlite-vec) instead of a scan.
//
// In strict mode the pool is ActiveCandidates(candidateScope): an existing
// rule must have every tag of the new claim (AND, same as find). Shared
// tags alone ([go,style] vs [python,style]) do not qualify, so a foreign
// project cannot hard-block. The default advisory_only mode keeps that
// cross-project recall signal but downgrades those hits to advisory.
//
// candidateScope is the scope of the proposed (not-yet-stored) claim. When
// nil, strict mode falls back to a global pool — that is the safe behaviour
// at non-write entry points (link, mcp_add) where the caller did not pass
// scope. AddRecord always passes the real scope.
func (v *Vault) mergeEmbedDuplicatesVec(claim string, query []float32, ok bool, lexical []DuplicateCandidate, trace string) ([]DuplicateCandidate, []DuplicateCandidate, error) {
	return v.mergeEmbedDuplicatesScope(claim, query, ok, lexical, nil, trace)
}

// mergeEmbedDuplicatesScope is mergeEmbedDuplicatesVec with an explicit
// candidate scope. Callers that know the proposed scope (the AddRecord
// path) pass it here; cross-scope policy applies it directly.
func (v *Vault) mergeEmbedDuplicatesScope(claim string, query []float32, ok bool, lexical []DuplicateCandidate, candidateScope []string, trace string) ([]DuplicateCandidate, []DuplicateCandidate, error) {
	if v.embed == nil || !ok {
		return lexical, nil, nil
	}
	start := time.Now()
	vectors, err := v.store.RuleVectors(v.embed.Model())
	if err != nil {
		v.emit(TelemetryEvent{Op: "embed_unavailable", Code: "vector_read_failed", LatencyMS: time.Since(start).Milliseconds()}, trace)
		return lexical, nil, nil
	}
	if len(vectors) == 0 {
		return lexical, nil, nil
	}
	// Strict mode: AND-filter the pool by candidateScope (existing ⊇ candidate).
	// If candidateScope is unknown, strict degrades to advisory_only rather
	// than risk blocking the write.
	scopeForPool := []string(nil) // nil = no scope filter on the pool
	if v.embedCrossScope == EmbedCrossScopeStrict && len(candidateScope) > 0 {
		scopeForPool = candidateScope
	}
	records, err := v.store.ActiveCandidates(scopeForPool, 0)
	if err != nil {
		v.emit(TelemetryEvent{Op: "embed_unavailable", Code: "vector_read_failed", LatencyMS: time.Since(start).Milliseconds()}, trace)
		return lexical, nil, nil
	}
	if dormant, err := v.store.DormantCandidates(scopeForPool); err == nil {
		records = append(records, dormant...)
	}

	q := query
	var blocking, advisory []DuplicateCandidate
	var pending []DuplicateCandidate
	seen := map[string]struct{}{}
	for _, c := range lexical {
		seen[c.ID] = struct{}{}
	}
	for _, rec := range records {
		vec, ok := vectors[rec.ID]
		if !ok {
			continue
		}
		if _, ok := seen[rec.ID]; ok {
			continue
		}
		score := cosine(q, vec)
		if score < v.embedThresh {
			continue
		}
		cand := DuplicateCandidate{ID: rec.ID, Score: score, Claim: rec.Claim}
		// In advisory_only mode, cross-scope hits (when candidateScope is
		// known) are downgraded to advisory so the cross-project recall
		// signal stays visible without risking a hard block.
		if v.embedCrossScope == EmbedCrossScopeAdvisoryOnly &&
			len(candidateScope) > 0 && !scopesOverlap(candidateScope, rec.Scope) {
			advisory = append(advisory, cand)
			continue
		}
		pending = append(pending, cand)
	}
	ctx, cancel := context.WithTimeout(context.Background(), v.embedTimeout)
	defer cancel()
	relBlock, relAdv := v.splitCandidatesByRelate(ctx, claim, pending, trace)
	blocking = append(blocking, relBlock...)
	advisory = append(advisory, relAdv...)
	sort.Slice(blocking, func(i, j int) bool { return blocking[i].Score > blocking[j].Score })
	sort.Slice(advisory, func(i, j int) bool { return advisory[i].Score > advisory[j].Score })
	if len(blocking) > maxDuplicateCandidates {
		blocking = blocking[:maxDuplicateCandidates]
	}
	if len(advisory) > maxDuplicateCandidates {
		advisory = advisory[:maxDuplicateCandidates]
	}

	if len(advisory) > 0 {
		v.emit(TelemetryEvent{Op: "embed_advisory", RuleHitCount: len(advisory), LatencyMS: time.Since(start).Milliseconds()}, trace)
	}
	if len(blocking) > 0 {
		v.emit(TelemetryEvent{Op: "write_rejected", Code: "embed_duplicate", RuleHitCount: len(blocking), LatencyMS: time.Since(start).Milliseconds()}, trace)
		return blocking, advisory, &WriteGuardError{
			Code:       "duplicate",
			Message:    "semantically similar active rule already exists",
			Candidates: blocking,
			Hint: "this rule matches an existing one by meaning; reinforce it if the user " +
				"repeated the same policy, supersede it if the policy changed, " +
				"or reword the claim to distinguish them",
		}
	}
	v.emit(TelemetryEvent{Op: "embed", LatencyMS: time.Since(start).Milliseconds()}, trace)
	return lexical, advisory, nil
}

// cosine returns the cosine similarity of two equal-length vectors, or 0 when
// they are empty, of different lengths, or degenerate.
func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na <= 0 || nb <= 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func scopesOverlap(a, b []string) bool {
	seen := make(map[string]struct{}, len(a))
	for _, scope := range a {
		seen[strings.ToLower(scope)] = struct{}{}
	}
	for _, scope := range b {
		if _, ok := seen[strings.ToLower(scope)]; ok {
			return true
		}
	}
	return false
}
