package imprint

import (
	"errors"
	"testing"
	"time"
)

func TestAddRejectsDuplicateActiveClaim(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	first, err := v.Add("Always use pnpm workspaces", []string{"js", "packages"}, "team policy", 0.6)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.Add("  always use PNPM workspaces ", []string{"js"}, "repeated policy", 0.6)
	var guarded *WriteGuardError
	if !errors.As(err, &guarded) {
		t.Fatalf("error = %v, want WriteGuardError", err)
	}
	if guarded.Code != "duplicate" || len(guarded.Candidates) != 1 || guarded.Candidates[0].ID != first.ID {
		t.Fatalf("guard = %+v", guarded)
	}
}

func TestAddAllowsSameClaimInUnrelatedScope(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Add("Keep names concise", []string{"go"}, "go policy", 0.6); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Add("Keep names concise", []string{"design"}, "design policy", 0.6); err != nil {
		t.Fatalf("unrelated scope rejected: %v", err)
	}
}

func TestWritePrivacyGuards(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Add("Store credential", []string{"security"}, "password=hunter22", 0.6); err == nil {
		t.Fatal("secret add was accepted")
	}
	added, err := v.Add("Keep credentials external", []string{"security"}, "team policy", 0.6)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Reinforce(added.ID, "contact dev@company.com"); err == nil {
		t.Fatal("email evidence was accepted")
	}
	if _, err := v.Supersede(added.ID, "Use private host", []string{"security"}, "host 10.0.0.8", "service at 10.0.0.8"); err == nil {
		t.Fatal("private IP supersede text was accepted")
	}
	if _, err := v.AddWithSources("Cite safe docs", []string{"docs"}, "policy", 0.6, []DocRef{{Path: "../.env"}}); err == nil {
		t.Fatal("unsafe source path was accepted")
	}
}

func TestWritePrivacyFieldAwareClaim(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Add("Rotate keys", []string{"security"}, "password=hunter22", 0.6); err == nil {
		t.Fatal("secret in claim was accepted")
	}
	claim := "Document support email dev@example.com and RFC5737 hosts"
	if _, err := v.Add(claim, []string{"security"}, "team policy", 0.6); err != nil {
		t.Fatalf("field-aware claim rejected: %v", err)
	}
	if _, err := v.Add("Another rule", []string{"security"}, "reach us at dev@company.com", 0.6); err == nil {
		t.Fatal("email in text was accepted")
	}
}

// The local check compares whole claims. Rewordings share most words with
// negations and narrower conditions, so without an embedder all of them write.
func TestAddWithoutEmbedderAllowsReworded(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, claim := range []string{
		"Always use pnpm workspaces for frontend packages",
		"Use pnpm workspaces for frontend packages always",
		"Never use pnpm workspaces for frontend packages",
		"Always use pnpm workspaces for frontend packages in CI",
	} {
		res, err := v.Add(claim, []string{"js"}, "policy", 0.6)
		if err != nil {
			t.Fatalf("%q rejected: %v", claim, err)
		}
		if len(res.Similar) != 0 {
			t.Fatalf("%q returned advisories without an embedder: %+v", claim, res.Similar)
		}
	}
}

func TestReportListsExactDuplicatesOnly(t *testing.T) {
	v, err := Open(OpenOptions{Dir: t.TempDir(), Now: func() time.Time { return day(0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	rec := func(id, claim string, scope ...string) *Record {
		return &Record{
			ID: id, Claim: claim, Scope: scope, Confidence: 0.7, Status: StatusActive,
			CreatedAt: day(0), UpdatedAt: day(0),
			EvidenceLog: []Evidence{{At: day(0), Kind: EvidenceOriginal, Text: "policy"}},
		}
	}
	// Import skips the write gate, which is how exact pairs reach a vault.
	if _, err := v.ImportRecords([]*Record{
		rec("r-2026-01-01-001", "Prefer tabs over spaces for Go code", "go"),
		rec("r-2026-01-01-002", "prefer tabs over spaces for go code", "go", "style"),
		rec("r-2026-01-01-003", "Prefer spaces over tabs for Go code", "go"),
		rec("r-2026-01-01-004", "Prefer tabs over spaces for Go code", "design"),
	}); err != nil {
		t.Fatal(err)
	}
	report, err := v.Report(30)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Duplicates) != 1 {
		t.Fatalf("duplicates = %+v, want one exact pair", report.Duplicates)
	}
	got := report.Duplicates[0]
	ids := map[string]bool{got.A: true, got.B: true}
	if !ids["r-2026-01-01-001"] || !ids["r-2026-01-01-002"] || got.Score != 1 {
		t.Fatalf("pair = %+v", got)
	}
}
