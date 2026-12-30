package imprint

import (
	"context"
	"errors"
	"testing"
	"time"
)

// stubEmbedder is a deterministic in-process stand-in for the Python sidecar:
// it hashes each text into a small vector so identical-meaning claims land
// close together and unrelated ones do not.
type stubEmbedder struct {
	model      string
	vecs       map[string][]float32
	relate     map[string]RelateScores
	fail       bool
	relateFail bool
	dim        int
	called     int
}

func newStub(dim int) *stubEmbedder {
	return &stubEmbedder{
		model:  "stub-model",
		vecs:   map[string][]float32{},
		relate: map[string]RelateScores{},
		dim:    dim,
	}
}

func relateKey(a, b string) string { return a + "\x00" + b }

func (s *stubEmbedder) setRelate(a, b string, sc RelateScores) {
	s.relate[relateKey(a, b)] = sc
}

func (s *stubEmbedder) Relate(ctx context.Context, pairs [][2]string) ([]RelateScores, error) {
	if s.relateFail {
		return nil, errors.New("relate down")
	}
	out := make([]RelateScores, len(pairs))
	for i, p := range pairs {
		if sc, ok := s.relate[relateKey(p[0], p[1])]; ok {
			out[i] = sc
			continue
		}
		out[i] = RelateScores{Entailment: 0.9, Contradiction: 0.05}
	}
	return out, nil
}

func (s *stubEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	s.called++
	if s.fail {
		return nil, errors.New("sidecar down")
	}
	out := make([][]float32, 0, len(texts))
	for _, t := range texts {
		if v, ok := s.vecs[t]; ok {
			out = append(out, v)
			continue
		}
		v := hashVector(t, s.dim)
		s.vecs[t] = v
		out = append(out, v)
	}
	return out, nil
}

func (s *stubEmbedder) Model() string { return s.model }

// lazyModelStub reports an empty Model() until Health runs, like a fresh CLI
// process before the sidecar has been probed.
type lazyModelStub struct {
	*stubEmbedder
	probed bool
}

func (s *lazyModelStub) Model() string {
	if !s.probed {
		return ""
	}
	return s.stubEmbedder.Model()
}

func (s *lazyModelStub) Health(_ context.Context) (bool, string, error) {
	s.probed = true
	return true, s.stubEmbedder.model, nil
}

// hashVector builds a stable unit-ish vector from a text. Semantically related
// texts are made to share most components so cosine is high.
func hashVector(text string, dim int) []float32 {
	vec := make([]float32, dim)
	var h uint32 = 2166136261
	for i := 0; i < dim; i++ {
		h = h*16777619 + uint32(i)*31
		for _, r := range text {
			h = h*16777619 + uint32(r)
		}
		vec[i] = float32(int(h)%1000)/1000 - 0.5
	}
	return vec
}

// closeTo nudges two vectors together so their cosine clears the threshold —
// how a paraphrase looks to a real embedding model.
func (s *stubEmbedder) makeSimilar(a, b string, similarity float64) {
	va := hashVector(a, s.dim)
	vb := make([]float32, s.dim)
	for i := range va {
		vb[i] = float32(float64(va[i])*similarity + (1-similarity)*(float64(i)/float64(s.dim)-0.5))
	}
	s.vecs[a] = va
	s.vecs[b] = vb
}

func embedVault(t *testing.T, stub Embedder, thresh float64) *Vault {
	t.Helper()
	v, err := Open(OpenOptions{
		Dir:                     t.TempDir(),
		Now:                     func() time.Time { return day(0) },
		Embed:                   stub,
		EmbedDuplicateThreshold: thresh,
		EmbedTimeout:            time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

// A paraphrase shares few words with the original, so only the semantic gate
// can catch it.
func TestEmbedBlocksSemanticDuplicate(t *testing.T) {
	stub := newStub(64)
	stub.makeSimilar(
		"Go exported identifiers must use PascalCase",
		"Exported things use Pascal Case naming",
		0.95,
	)
	v := embedVault(t, stub, 0.70)

	if _, err := v.Add("Go exported identifiers must use PascalCase", []string{"go", "naming"}, "use PascalCase", 0.8); err != nil {
		t.Fatal(err)
	}
	// storeEmbedding is synchronous: the vector has landed before Add returns.
	if n, _ := v.store.VectorCount(stub.Model()); n != 1 {
		t.Fatalf("vector not stored after add: count=%d", n)
	}

	_, err := v.Add("Exported things use Pascal Case naming", []string{"go", "naming"}, "naming", 0.8)
	if err == nil {
		t.Fatal("semantic duplicate was accepted")
	}
	var guard *WriteGuardError
	if !errors.As(err, &guard) {
		t.Fatalf("expected WriteGuardError, got %T: %v", err, guard)
	}
	if guard.Code != "duplicate" {
		t.Fatalf("code = %q", guard.Code)
	}
	if len(guard.Candidates) == 0 {
		t.Fatal("no candidates returned")
	}
	// The hint must expose both reinforce and supersede: cosine cannot tell a
	// restatement from an opposite policy.
	if !containsAll(guard.Hint, "reinforce", "supersede") {
		t.Fatalf("hint must offer reinforce and supersede: %q", guard.Hint)
	}
}

// /relate disabled or erroring must not turn cosine hits into hard blocks.
// duplicate_high_cosine_block still applies when it is set.
func TestEmbedRelateUnavailableStillWrites(t *testing.T) {
	const first = "Go exported identifiers must use PascalCase"
	const paraphrase = "Exported things use Pascal Case naming"
	stub := newStub(64)
	stub.relateFail = true
	stub.makeSimilar(first, paraphrase, 0.95)
	v := embedVault(t, stub, 0.70)
	if _, err := v.Add(first, []string{"go", "naming"}, "use PascalCase", 0.8); err != nil {
		t.Fatal(err)
	}
	res, err := v.Add(paraphrase, []string{"go", "naming"}, "naming", 0.8)
	if err != nil {
		t.Fatalf("write blocked while relate was down: %v", err)
	}
	if res.ID == "" {
		t.Fatal("empty id")
	}

	const again = "Public Go names are written in PascalCase"
	stub.makeSimilar(first, again, 0.99)
	v.duplicateHighCosBlock = 0.80
	if _, err := v.Add(again, []string{"go", "naming"}, "naming", 0.8); err == nil {
		t.Fatal("high-cosine block did not apply while relate was down")
	}
}

// A dead or absent sidecar must never block a write.
func TestEmbedUnavailableStillWrites(t *testing.T) {
	stub := newStub(64)
	stub.fail = true
	v := embedVault(t, stub, 0.70)
	res, err := v.Add("Go exported identifiers must use PascalCase", []string{"go", "naming"}, "use PascalCase", 0.8)
	if err != nil {
		t.Fatalf("write blocked when embed plugin is down: %v", err)
	}
	if res.ID == "" {
		t.Fatal("empty id")
	}
	// And an exact duplicate is still rejected.
	if _, err := v.Add("go exported identifiers must use pascalcase", []string{"go", "naming"}, "dup", 0.8); err == nil {
		t.Fatal("exact duplicate accepted while embed was down")
	}
}

// Exact duplicates are rejected before the sidecar is asked, so neither its
// scores nor its latency can change the outcome.
func TestExactDuplicateSkipsEmbedder(t *testing.T) {
	const claim = "Prefer tabs over spaces for Go code"
	stub := newStub(64)
	stub.setRelate(claim, claim, RelateScores{Contradiction: 0.99})
	v := embedVault(t, stub, 0.70)
	first, err := v.Add(claim, []string{"go"}, "tabs", 0.8)
	if err != nil {
		t.Fatal(err)
	}
	called := stub.called
	_, err = v.Add(claim, []string{"go", "style"}, "tabs", 0.8)
	var guard *WriteGuardError
	if !errors.As(err, &guard) {
		t.Fatalf("error = %v, want WriteGuardError", err)
	}
	if guard.Code != "duplicate" || len(guard.Candidates) != 1 || guard.Candidates[0].ID != first.ID {
		t.Fatalf("guard = %+v", guard)
	}
	if stub.called != called {
		t.Fatalf("exact duplicate called the embedder %d times", stub.called-called)
	}
}

// hangingRelate answers Embed but holds /relate until the caller gives up.
type hangingRelate struct{ *stubEmbedder }

func (h hangingRelate) Relate(ctx context.Context, _ [][2]string) ([]RelateScores, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRelateTimeoutStillWrites(t *testing.T) {
	const first = "Go exported identifiers must use PascalCase"
	const paraphrase = "Exported things use Pascal Case naming"
	stub := newStub(64)
	stub.makeSimilar(first, paraphrase, 0.95)
	v := embedVault(t, hangingRelate{stub}, 0.70)
	v.embedTimeout = 50 * time.Millisecond
	if _, err := v.Add(first, []string{"go"}, "pascal", 0.8); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := v.Add(paraphrase, []string{"go"}, "naming", 0.8); err != nil {
		t.Fatalf("write blocked by a relate timeout: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("write waited %s on relate", took)
	}
	if _, err := v.Add(first, []string{"go"}, "pascal", 0.8); err == nil {
		t.Fatal("exact duplicate accepted during a relate timeout")
	}
}

// Rules written before embed was enabled have no vector: exact duplicates are
// caught at once, paraphrases only after a backfill.
func TestMissingVectorsNeedBackfillForParaphrases(t *testing.T) {
	const first = "Go exported identifiers must use PascalCase"
	const before = "Exported things use Pascal Case naming"
	const after = "Public Go names are written in PascalCase"
	stub := newStub(64)
	stub.makeSimilar(first, before, 0.95)
	stub.makeSimilar(first, after, 0.95)
	v := embedVault(t, stub, 0.70)
	seed, err := v.Add(first, []string{"go"}, "pascal", 0.8)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.store.DeleteRuleVectors([]string{seed.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Add(first, []string{"go"}, "pascal", 0.8); err == nil {
		t.Fatal("exact duplicate accepted for a rule without a vector")
	}
	written, err := v.Add(before, []string{"go"}, "naming", 0.8)
	if err != nil {
		t.Fatalf("paraphrase of a rule without a vector: %v", err)
	}
	if _, err := v.Forget(written.ID); err != nil {
		t.Fatal(err)
	}
	if res := v.BackfillEmbeddings(0, false, false, 0); res.Encoded != 1 {
		t.Fatalf("backfill = %+v", res)
	}
	if _, err := v.Add(after, []string{"go"}, "naming", 0.8); err == nil {
		t.Fatal("paraphrase accepted after backfill")
	}
}

// Opposite policies built from the same words must write and surface once.
func TestSwappedWordsConflictSurfacesOnce(t *testing.T) {
	const a = "Prefer tabs over spaces for Go code"
	const b = "Prefer spaces over tabs for Go code"
	stub := newStub(64)
	stub.makeSimilar(a, b, 0.95)
	stub.setRelate(b, a, RelateScores{Contradiction: 0.88, Entailment: 0.05})
	v := embedVault(t, stub, 0.70)

	if _, err := v.Add(a, []string{"go"}, "tabs", 0.8); err != nil {
		t.Fatal(err)
	}
	res, err := v.Add(b, []string{"go"}, "spaces", 0.8)
	if err != nil {
		t.Fatalf("antonym pair was rejected: %v", err)
	}
	if len(res.Similar) != 1 {
		t.Fatalf("similar = %d, want 1 unique rule: %+v", len(res.Similar), res.Similar)
	}
	if res.Similar[0].Score < 0.70 {
		t.Fatalf("score is not the cosine: %+v", res.Similar[0])
	}
}

// Polarity must flip a blocking candidate into an advisory one.
func TestEmbedAdvisoryOnRelateConflict(t *testing.T) {
	stub := newStub(64)
	stub.makeSimilar("Use tabs for indentation", "Never use tabs for indentation", 0.98)
	stub.setRelate(
		"Never use tabs for indentation", "Use tabs for indentation",
		RelateScores{Contradiction: 0.92, Entailment: 0.03},
	)
	v := embedVault(t, stub, 0.70)

	if _, err := v.Add("Use tabs for indentation", []string{"go", "style"}, "tabs", 0.8); err != nil {
		t.Fatal(err)
	}

	res, err := v.Add("Never use tabs for indentation", []string{"go", "style"}, "no tabs", 0.8)
	if err != nil {
		t.Fatalf("opposite policy was rejected: %v", err)
	}
	if len(res.Similar) == 0 {
		t.Fatal("advisory candidates missing for a relate contradiction conflict")
	}
}

// Vectors must not survive the rules they belong to.
func TestEmbedVectorsFollowRuleLifecycle(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)
	added, err := v.Add("Keep functions under 50 lines", []string{"go"}, "short", 0.8)
	if err != nil {
		t.Fatal(err)
	}
	waitVectors(t, v, stub.Model(), 1)

	// supersede: old vector dropped, successor gets one
	if _, err := v.Supersede(added.ID, "Keep functions under 80 lines", []string{"go"}, "user correction", "80 lines"); err != nil {
		t.Fatal(err)
	}
	waitVectors(t, v, stub.Model(), 1)

	if _, err := v.Forget(v.mustID(t, "Keep functions under 80 lines")); err != nil {
		t.Fatal(err)
	}
	waitVectors(t, v, stub.Model(), 0)
}

func (v *Vault) mustID(t *testing.T, claim string) string {
	t.Helper()
	recs, err := v.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Claim == claim {
			return r.ID
		}
	}
	t.Fatalf("rule %q not found", claim)
	return ""
}

func waitVectors(t *testing.T, v *Vault, model string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := v.store.VectorCount(model); n == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := v.store.VectorCount(model)
	t.Fatalf("vector count = %d, want %d", got, want)
}

// A write must embed the claim exactly once: the same vector serves the
// duplicate check and the vector store (two ONNX round-trips would double
// write latency).
func TestAddEmbedsClaimOnce(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)
	if _, err := v.Add("Keep functions under 50 lines", []string{"go"}, "short", 0.8); err != nil {
		t.Fatal(err)
	}
	if stub.called != 1 {
		t.Fatalf("embed calls = %d, want 1", stub.called)
	}
	if n, _ := v.store.VectorCount(stub.Model()); n != 1 {
		t.Fatalf("vector count = %d, want 1", n)
	}
}

// Find must lift a zero-lexical-hit rule when its vector is close to the
// query vector, and leave the floor unchanged when it is not.
func TestFindSemanticRecallLiftsZeroHitRule(t *testing.T) {
	stub := newStub(64)
	const claim = "Wrap errors with %w"
	const query = "fault propagation strategy" // zero token overlap with claim
	stub.makeSimilar(query, claim, 0.95)
	v := embedVault(t, stub, 0.70)
	if _, err := v.Add(claim, []string{"go"}, "wrap", 0.8); err != nil {
		t.Fatal(err)
	}

	hits, err := v.Find(nil, query, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %d, want 1", len(hits))
	}
	// Zero-hit floor would be 0.9*(0.3*0.8)+0.1*0.8 = 0.296; the semantic
	// score 0.9*(cos~0.95*0.8)+0.1*0.8 must clear it decisively.
	floor := 0.9*(zeroHitFloor*0.8) + 0.1*0.8
	if hits[0].Score <= floor+0.05 {
		t.Fatalf("semantic recall did not lift the hit: score=%v floor=%v", hits[0].Score, floor)
	}
}

// Without a similar vector the zero-hit rule stays on the floor, and with no
// embedder at all the score is exactly the floor — recall must never invent
// similarity.
func TestFindSemanticRecallFloorPreserved(t *testing.T) {
	const claim = "Wrap errors with %w"
	const query = "fault propagation strategy"

	stub := newStub(64) // no makeSimilar: query and claim hash far apart
	v := embedVault(t, stub, 0.70)
	if _, err := v.Add(claim, []string{"go"}, "wrap", 0.8); err != nil {
		t.Fatal(err)
	}
	hits, err := v.Find(nil, query, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %d, want 1", len(hits))
	}
	floor := 0.9*(zeroHitFloor*0.8) + 0.1*0.8
	if hits[0].Score > floor+0.05 {
		t.Fatalf("unrelated rule was lifted: score=%v floor=%v", hits[0].Score, floor)
	}

	plain, err := Open(OpenOptions{Dir: t.TempDir(), Now: func() time.Time { return day(0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	if _, err := plain.Add(claim, []string{"go"}, "wrap", 0.8); err != nil {
		t.Fatal(err)
	}
	phits, err := plain.Find(nil, query, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(phits) != 1 {
		t.Fatalf("hits = %d, want 1", len(phits))
	}
	want := float64(int(floor*10000)) / 10000
	if phits[0].Score != want {
		t.Fatalf("no-embed floor = %v, want %v", phits[0].Score, want)
	}
}

// A dead sidecar must not break find: results fall back to lexical ranking.
func TestFindDegradesWhenEmbedDown(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)
	if _, err := v.Add("Wrap errors with %w", []string{"go"}, "wrap", 0.8); err != nil {
		t.Fatal(err)
	}
	stub.fail = true
	if _, err := v.Find(nil, "wrap errors", 5); err != nil {
		t.Fatalf("find failed with dead sidecar: %v", err)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestClassifyRelateScores(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	block, adv := v.classifyDuplicateCandidate(0.5, RelateScores{Contradiction: 0.8, Entailment: 0.1})
	if block || !adv {
		t.Fatalf("high contradiction should be advisory")
	}
	block, adv = v.classifyDuplicateCandidate(0.5, RelateScores{Contradiction: 0.1, Entailment: 0.8})
	if !block || adv {
		t.Fatalf("high entailment should block")
	}
	v.duplicateHighCosBlock = 0.88
	block, adv = v.classifyDuplicateCandidate(0.91, RelateScores{Contradiction: 0.05, Entailment: 0.1})
	if !block || adv {
		t.Fatalf("high cosine fallback should block when enabled")
	}
	block, adv = v.classifyDuplicateCandidate(0.91, RelateScores{Contradiction: 0.5, Entailment: 0.1})
	if block || !adv {
		t.Fatalf("contradiction still wins over high cosine")
	}
}

// Dry-run must probe the sidecar for model id before scanning rule_vectors.
// Otherwise Model() is empty and every rule looks missing even when vectors exist.
func TestBackfillDryRunLazyModel(t *testing.T) {
	stub := &lazyModelStub{stubEmbedder: newStub(64)}
	v := embedVault(t, stub, 0.70)
	rec, err := v.Add("Use tabs for indentation", []string{"go"}, "doc", 0.7)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a vault that was backfilled while the sidecar was up (vectors exist).
	claim := "Use tabs for indentation"
	if err := v.store.UpsertRuleVector(rec.ID, stub.stubEmbedder.model, hashVector(claim, 64), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	res := v.BackfillEmbeddings(0, false, true, 0)
	if res.Scanned != 0 {
		t.Fatalf("dry-run with existing vectors should scan 0, got %d", res.Scanned)
	}
}

// Backfill: rules that pre-date embed enablement (no vector row) must get
// encoded on demand. Dry-run reports without writing. Force re-encodes
// rules that already have a vector.
func TestBackfillEmbedsMissingRules(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)

	for _, claim := range []string{"Use tabs for indentation", "Always wrap errors", "Avoid global state"} {
		if _, err := v.Add(claim, []string{"go"}, "doc", 0.7); err != nil {
			t.Fatal(err)
		}
	}
	waitVectors(t, v, stub.Model(), 3)

	// Wipe vectors to simulate a pre-embed vault.
	recs, err := v.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = r.ID
	}
	if err := v.store.DeleteRuleVectors(ids); err != nil {
		t.Fatal(err)
	}

	// Dry-run reports the count without writing.
	res := v.BackfillEmbeddings(0, false, true, 0)
	if !res.DryRun {
		t.Fatalf("dry-run flag missing: %+v", res)
	}
	if res.Scanned != 3 {
		t.Fatalf("dry-run should report 3 missing, got %d", res.Scanned)
	}
	if n, _ := v.store.VectorCount(stub.Model()); n != 0 {
		t.Fatalf("dry-run wrote vectors: count=%d", n)
	}

	// Real run actually writes.
	res = v.BackfillEmbeddings(0, false, false, 0)
	if res.Encoded != 3 {
		t.Fatalf("encoded = %d, want 3", res.Encoded)
	}
	waitVectors(t, v, stub.Model(), 3)

	// Idempotent: a second pass with force=false encodes nothing new.
	res = v.BackfillEmbeddings(0, false, false, 0)
	if res.Scanned != 0 {
		t.Fatalf("idempotent re-run scanned: %d, want 0", res.Scanned)
	}
}

// Force mode re-encodes everything — the path taken after a model upgrade.
func TestBackfillForceReencodes(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)
	for _, claim := range []string{"Use tabs for indentation", "Always wrap errors"} {
		if _, err := v.Add(claim, []string{"go"}, "doc", 0.7); err != nil {
			t.Fatal(err)
		}
	}
	waitVectors(t, v, stub.Model(), 2)
	called := stub.called

	res := v.BackfillEmbeddings(0, true, false, 0)
	if res.Scanned != 2 || res.Encoded != 2 {
		t.Fatalf("force backfill = %+v, want Scanned=2 Encoded=2", res)
	}
	if stub.called <= called {
		t.Fatalf("force did not re-embed: calls=%d", stub.called)
	}
}

// Backfill with no embedder installed is a silent no-op (Scanned=0). The
// user gets no rows encoded and no error.
func TestBackfillWithoutEmbedder(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir(), Now: func() time.Time { return day(0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	if _, err := v.Add("Use tabs for indentation", []string{"go"}, "doc", 0.7); err != nil {
		t.Fatal(err)
	}
	res := v.BackfillEmbeddings(0, false, false, 0)
	if res.Scanned != 0 || res.Encoded != 0 || res.Failed != 0 || len(res.FailedIDs) != 0 {
		t.Fatalf("backfill without embedder should be zero result, got %+v", res)
	}
	if !res.NoEmbedder {
		t.Fatal("NoEmbedder should be set when the plugin is not wired")
	}
}

// Limit caps how many rules a backfill pass encodes.
func TestBackfillLimit(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)
	for _, claim := range []string{"Use tabs for indentation", "Always wrap errors", "Avoid global state"} {
		if _, err := v.Add(claim, []string{"go"}, "doc", 0.7); err != nil {
			t.Fatal(err)
		}
	}
	waitVectors(t, v, stub.Model(), 3)
	// Wipe all vectors.
	recs, _ := v.loadAll()
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = r.ID
	}
	if err := v.store.DeleteRuleVectors(ids); err != nil {
		t.Fatal(err)
	}

	res := v.BackfillEmbeddings(2, false, false, 0)
	if res.Encoded != 2 {
		t.Fatalf("encoded = %d, want 2", res.Encoded)
	}
	if res.Scanned != 2 {
		t.Fatalf("scanned = %d, want 2 (limit caps the work)", res.Scanned)
	}
}

// Import wipes rule_vectors and must re-encode the imported rules. Without
// this, every imported vault has a silent blank semantic layer until the
// user notices — see Issue 6.
func TestImportRecordsTriggersBackfill(t *testing.T) {
	stub := newStub(64)
	v := embedVault(t, stub, 0.70)
	recs := []*Record{
		{
			ID:          "r-2026-09-23-001",
			Scope:       []string{"go"},
			Claim:       "Use tabs for indentation",
			Confidence:  0.7,
			Status:      StatusActive,
			CreatedAt:   day(0),
			UpdatedAt:   day(0),
			EvidenceLog: []Evidence{{At: day(0), Kind: EvidenceOriginal, Text: "tabs"}},
		},
		{
			ID:          "r-2026-09-23-002",
			Scope:       []string{"go"},
			Claim:       "Always wrap errors",
			Confidence:  0.7,
			Status:      StatusActive,
			CreatedAt:   day(0),
			UpdatedAt:   day(0),
			EvidenceLog: []Evidence{{At: day(0), Kind: EvidenceOriginal, Text: "wrap"}},
		},
	}
	if _, err := v.ImportRecords(recs); err != nil {
		t.Fatal(err)
	}
	waitVectors(t, v, stub.Model(), 2)
}

// Sidecar down during import must not fail the import, but BackfillResult
// has to tell the caller to re-run backfill — otherwise the CLI stays silent.
func TestImportRecordsSidecarDownReportsFailed(t *testing.T) {
	stub := newStub(64)
	stub.fail = true
	v := embedVault(t, stub, 0.70)
	recs := []*Record{
		{
			ID: "r-2026-09-23-001", Scope: []string{"go"}, Claim: "Use tabs for indentation",
			Confidence: 0.7, Status: StatusActive, CreatedAt: day(0), UpdatedAt: day(0),
			EvidenceLog: []Evidence{{At: day(0), Kind: EvidenceOriginal, Text: "tabs"}},
		},
	}
	res, err := v.ImportRecords(recs)
	if err != nil {
		t.Fatalf("import failed: %v", err)
	}
	if res.Failed != 1 || len(res.FailedIDs) != 1 {
		t.Fatalf("sidecar-down backfill = %+v, want Failed=1", res)
	}
	if n, _ := v.store.VectorCount(stub.Model()); n != 0 {
		t.Fatalf("vectors written while sidecar down: %d", n)
	}
}

// cross_scope_policy=strict: a high-cosine hit in a different scope must
// not surface at all (filtered out of the candidate pool). The default
// advisory_only keeps the cross-project recall signal.
func TestEmbedCrossScopeStrictFilters(t *testing.T) {
	stub := newStub(64)
	stub.makeSimilar("Use tabs for indentation", "Use spaces for indentation", 0.95)
	v := embedVault(t, stub, 0.70)
	v.embedCrossScope = EmbedCrossScopeStrict

	if _, err := v.Add("Use tabs for indentation", []string{"go", "style"}, "tabs", 0.7); err != nil {
		t.Fatal(err)
	}
	// Different scope — strict mode must not surface as advisory or blocker.
	res, err := v.Add("Use spaces for indentation", []string{"python", "style"}, "spaces", 0.7)
	if err != nil {
		t.Fatalf("strict mode rejected: %v", err)
	}
	if len(res.Similar) > 0 {
		t.Fatalf("strict mode surfaced cross-scope advisory: %+v", res.Similar)
	}
}

// strict is AND (candidate ⊆ existing), not overlap: a broader [go] rule
// must not enter the pool for a narrower [go, naming] add.
func TestEmbedCrossScopeStrictNestedTags(t *testing.T) {
	const a = "Go exported identifiers must use PascalCase"
	const b = "Exported things use Pascal Case naming"
	stub := newStub(64)
	stub.makeSimilar(a, b, 0.95)
	v := embedVault(t, stub, 0.70)
	v.embedCrossScope = EmbedCrossScopeStrict

	if _, err := v.Add(a, []string{"go"}, "pascal", 0.7); err != nil {
		t.Fatal(err)
	}
	res, err := v.Add(b, []string{"go", "naming"}, "naming", 0.7)
	if err != nil {
		t.Fatalf("nested-scope strict rejected: %v", err)
	}
	if len(res.Similar) > 0 {
		t.Fatalf("strict AND treated [go] as matching [go,naming]: %+v", res.Similar)
	}
}

// Default (advisory_only) policy keeps the cross-project recall signal:
// foreign-scope paraphrase surfaces as advisory, never blocks.
func TestEmbedCrossScopeAdvisoryOnlyKeepsRecall(t *testing.T) {
	stub := newStub(64)
	stub.makeSimilar("Use tabs for indentation", "Use spaces for indentation", 0.95)
	stub.setRelate(
		"Use spaces for indentation", "Use tabs for indentation",
		RelateScores{Contradiction: 0.88, Entailment: 0.05},
	)
	v := embedVault(t, stub, 0.70)
	// v.embedCrossScope stays at default (advisory_only).

	if _, err := v.Add("Use tabs for indentation", []string{"go", "style"}, "tabs", 0.7); err != nil {
		t.Fatal(err)
	}
	res, err := v.Add("Use spaces for indentation", []string{"python", "style"}, "spaces", 0.7)
	if err != nil {
		t.Fatalf("advisory_only rejected: %v", err)
	}
	if len(res.Similar) == 0 {
		t.Fatal("advisory_only should surface cross-scope paraphrase as advisory")
	}
}
