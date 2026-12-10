package session

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// schemaNode is the part of a JSON schema these tests read.
type schemaNode struct {
	Type                 any                    `json:"type"`
	Required             []string               `json:"required"`
	AdditionalProperties *bool                  `json:"additionalProperties"`
	Properties           map[string]*schemaNode `json:"properties"`
	Items                *schemaNode            `json:"items"`
}

// A review names the head it read of every PR (collie auto-merges an approved build only at that head), so the
// schema codex is held to requires reviewed_heads: one {pr_number, head_sha} per PR, every property required.
func TestTheReviewSchemaRequiresTheReviewedHeads(t *testing.T) {
	var root schemaNode
	if err := json.Unmarshal(reviewSchema, &root); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(root.Required, "reviewed_heads") {
		t.Fatalf("the review schema does not require reviewed_heads: required = %q", root.Required)
	}
	heads := root.Properties["reviewed_heads"]
	if heads == nil || heads.Type != "array" || heads.Items == nil {
		t.Fatalf("reviewed_heads is not an array of objects: %+v", heads)
	}
	item := heads.Items
	if item.Type != "object" || item.AdditionalProperties == nil || *item.AdditionalProperties {
		t.Errorf("a reviewed head is not a closed object: %+v", item)
	}
	want := map[string]string{"pr_number": "integer", "head_sha": "string"}
	for name, typ := range want {
		if p := item.Properties[name]; p == nil || p.Type != typ {
			t.Errorf("reviewed head property %s = %+v, want type %s", name, p, typ)
		}
	}
	got := slices.Clone(item.Required)
	slices.Sort(got)
	if strings.Join(got, ",") != "head_sha,pr_number" || len(item.Properties) != len(want) {
		t.Errorf("reviewed head: required %q, properties %d; want exactly pr_number and head_sha, both required", item.Required, len(item.Properties))
	}
	// codex --output-schema refuses an object with a property it does not require.
	var check func(path string, n *schemaNode)
	check = func(path string, n *schemaNode) {
		for name, p := range n.Properties {
			if !slices.Contains(n.Required, name) {
				t.Errorf("%s.%s is not required", path, name)
			}
			check(path+"."+name, p)
		}
		if n.Items != nil {
			check(path+"[]", n.Items)
		}
	}
	check("review", &root)
}

// The reviewed heads in a review's answer reach collie in the finished event as the agent wrote them.
func TestAReviewSendsItsReviewedHeads(t *testing.T) {
	m, api, repo, _ := env(t)
	heads := `[{"pr_number":9,"head_sha":"1111111111111111111111111111111111111111"},{"pr_number":10,"head_sha":"2222222222222222222222222222222222222222"}]`
	t.Setenv("FAKE_REVIEW", `{"verdict":"approve","summary":"Read both PRs.","reason":"","findings":[],"reviewed_heads":`+heads+`}`)
	run(t, m, reviewSession(96, "codex", repo))
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.reviews) != 1 {
		t.Fatalf("reviews sent = %q", api.reviews)
	}
	var sent struct {
		ReviewedHeads json.RawMessage `json:"reviewed_heads"`
	}
	if err := json.Unmarshal(api.reviews[0], &sent); err != nil {
		t.Fatal(err)
	}
	if string(sent.ReviewedHeads) != heads {
		t.Errorf("reviewed_heads sent = %s, want %s", sent.ReviewedHeads, heads)
	}
}

// A reviewer whose worktree starts at the PR's head is told to name that head in its answer.
func TestThePRHeadNoteAsksForTheReviewedHead(t *testing.T) {
	note := prHeadNote(machine.PullRequest{Repo: "acme/app", Number: 7}, "abc123", "collie/session-1")
	if !strings.Contains(note, "reviewed_heads") || !strings.Contains(note, "abc123") {
		t.Errorf("the PR head note does not ask for the reviewed head:\n%s", note)
	}
}
