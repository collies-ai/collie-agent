package session

import (
	"encoding/json"
	"fmt"
	"regexp"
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
	Enum                 []any                  `json:"enum"`
	Pattern              string                 `json:"pattern"`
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

// validate checks v against the subset of JSON Schema review.schema.json uses (type, enum, pattern, required,
// additionalProperties false, properties, items) and returns the first violation, or "" when v conforms.
func validate(path string, n *schemaNode, v any) string {
	types, ok := n.Type.([]any)
	if !ok {
		types = []any{n.Type}
	}
	typeOK := false
	for _, typ := range types {
		switch typ {
		case "object":
			_, typeOK = v.(map[string]any)
		case "array":
			_, typeOK = v.([]any)
		case "string":
			_, typeOK = v.(string)
		case "boolean":
			_, typeOK = v.(bool)
		case "integer":
			f, isNum := v.(float64)
			typeOK = isNum && f == float64(int64(f))
		case "null":
			typeOK = v == nil
		}
		if typeOK {
			break
		}
	}
	if !typeOK {
		return fmt.Sprintf("%s: %v is not of type %v", path, v, n.Type)
	}
	if n.Enum != nil && !slices.Contains(n.Enum, v) {
		return fmt.Sprintf("%s: %v is not one of %v", path, v, n.Enum)
	}
	if s, isString := v.(string); isString && n.Pattern != "" && !regexp.MustCompile(n.Pattern).MatchString(s) {
		return fmt.Sprintf("%s: %q does not match %s", path, s, n.Pattern)
	}
	if obj, isObj := v.(map[string]any); isObj {
		for _, name := range n.Required {
			if _, present := obj[name]; !present {
				return fmt.Sprintf("%s: %s is missing", path, name)
			}
		}
		for name, val := range obj {
			p := n.Properties[name]
			if p == nil {
				if n.AdditionalProperties != nil && !*n.AdditionalProperties {
					return fmt.Sprintf("%s: unknown property %s", path, name)
				}
				continue
			}
			if msg := validate(path+"."+name, p, val); msg != "" {
				return msg
			}
		}
	}
	if arr, isArr := v.([]any); isArr && n.Items != nil {
		for i, val := range arr {
			if msg := validate(fmt.Sprintf("%s[%d]", path, i), n.Items, val); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// G391: a round with a previous review accounts for every earlier blocking finding (previous_findings, resolved or
// still_open), and each still_open one comes back as a left_over finding that names it in continues. codex holds
// the reviewer to the schema, so the schema must take that lineage, take null on a first round, and refuse a
// continues or a status collie would refuse.
func TestTheReviewSchemaTakesFindingLineage(t *testing.T) {
	var root schemaNode
	if err := json.Unmarshal(reviewSchema, &root); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(root.Required, "previous_findings") {
		t.Errorf("the review schema does not require previous_findings: required = %q", root.Required)
	}
	if item := root.Properties["findings"].Items; !slices.Contains(item.Required, "continues") {
		t.Errorf("a finding does not require continues: required = %q", item.Required)
	}

	finding := func(origin, continues string) string {
		c := "null"
		if continues != "" {
			c = continues
		}
		return `{"pr_number":7,"path":"x.go","line":3,"blocking":true,"severity":"major","origin":` + origin + `,"continues":` + c + `,"body":"off by one"}`
	}
	review := func(previous string, findings ...string) string {
		return `{"verdict":"changes_requested","summary":"Read it.","reason":"","previous_findings":` + previous +
			`,"findings":[` + strings.Join(findings, ",") + `],"reviewed_heads":[{"pr_number":7,"head_sha":"abc"}]}`
	}
	cases := []struct {
		name, doc string
		ok        bool
	}{
		{"a first round with null", review("null", finding(`"new"`, "")), true},
		{"a first round with []", review("[]", finding(`"new"`, "")), true},
		{"a comment", review("null", `{"pr_number":7,"path":"x.go","line":3,"blocking":false,"severity":null,"origin":null,"continues":null,"body":"nit"}`), true},
		{"a later round with lineage",
			review(`[{"id":"R1-1","status":"resolved"},{"id":"R1-2","status":"still_open"}]`, finding(`"left_over"`, `"R1-2"`), finding(`"new"`, "")), true},
		{"previous_findings missing", `{"verdict":"approve","summary":"s","reason":"","findings":[],"reviewed_heads":[]}`, false},
		{"continues missing", review("null", `{"pr_number":7,"path":"x.go","line":3,"blocking":true,"severity":"major","origin":"new","body":"b"}`), false},
		{"a malformed continues", review(`[{"id":"R1-2","status":"still_open"}]`, finding(`"left_over"`, `"1-2"`)), false},
		{"a continues with a suffix", review(`[{"id":"R1-2","status":"still_open"}]`, finding(`"left_over"`, `"R1-2 again"`)), false},
		{"an unknown status", review(`[{"id":"R1-2","status":"fixed"}]`, finding(`"left_over"`, `"R1-2"`)), false},
		{"a malformed previous id", review(`[{"id":"2","status":"resolved"}]`), false},
		{"a previous finding without status", review(`[{"id":"R1-2"}]`), false},
		{"an extra property on a previous finding", review(`[{"id":"R1-2","status":"resolved","note":"x"}]`), false},
	}
	for _, c := range cases {
		var v any
		if err := json.Unmarshal([]byte(c.doc), &v); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		msg := validate("review", &root, v)
		if c.ok && msg != "" {
			t.Errorf("%s: refused, want accepted: %s", c.name, msg)
		}
		if !c.ok && msg == "" {
			t.Errorf("%s: accepted, want refused", c.name)
		}
	}
}

// The lineage in a review's answer reaches collie in the finished event as the agent wrote it.
func TestAReviewSendsItsFindingLineage(t *testing.T) {
	m, api, repo, _ := env(t)
	previous := `[{"id":"R1-1","status":"resolved"},{"id":"R1-2","status":"still_open"}]`
	findings := `[{"pr_number":9,"path":"x.go","line":3,"blocking":true,"severity":"major","origin":"left_over","continues":"R1-2","body":"still off by one"}]`
	t.Setenv("FAKE_REVIEW", `{"verdict":"changes_requested","summary":"Round 2.","reason":"","previous_findings":`+previous+`,"findings":`+findings+`,"reviewed_heads":[]}`)
	run(t, m, reviewSession(97, "codex", repo))
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.reviews) != 1 {
		t.Fatalf("reviews sent = %q", api.reviews)
	}
	var sent struct {
		PreviousFindings json.RawMessage `json:"previous_findings"`
		Findings         json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(api.reviews[0], &sent); err != nil {
		t.Fatal(err)
	}
	if string(sent.PreviousFindings) != previous || string(sent.Findings) != findings {
		t.Errorf("sent previous_findings = %s, findings = %s; want %s and %s", sent.PreviousFindings, sent.Findings, previous, findings)
	}
}
