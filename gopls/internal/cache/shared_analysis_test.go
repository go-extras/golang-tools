package cache

import (
	"encoding/json"
	"reflect"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
)

func TestRelocateSummary(t *testing.T) {
	a := protocol.URIFromPath("/work/w1")
	b := protocol.URIFromPath("/work/other")
	in := func(root protocol.DocumentURI, name string) protocol.DocumentURI {
		return protocol.DocumentURI(string(root) + "/" + name)
	}
	sibling := protocol.URIFromPath("/work/w10/x.go") // shares a's prefix, not its folder
	dep := protocol.URIFromPath("/modcache/dep/dep.go")
	summary := func(root protocol.DocumentURI) *analyzeSummary {
		argument, _ := json.Marshal(map[string]string{"uri": string(in(root, "p/a.go")), "path": in(root, "p/a.go").Path()})
		return &analyzeSummary{
			Compiles: true,
			Actions: actionMap{
				"printf": {
					Facts:     []byte("facts"),
					FactsHash: [32]byte{1},
					Diagnostics: []gobDiagnostic{{
						Location: protocol.Location{URI: in(root, "p/a.go"), Range: protocol.Range{Start: protocol.Position{Line: 3}}},
						Message:  "see " + in(root, "p/b.go").Path() + " and " + sibling.Path(),
						Related: []gobRelatedInformation{
							{Location: protocol.Location{URI: dep}, Message: "dependency"},
							{Location: protocol.Location{URI: sibling}, Message: "sibling"},
						},
						SuggestedFixes: []gobSuggestedFix{{
							Message:   "fix",
							TextEdits: []gobTextEdit{{Location: protocol.Location{URI: in(root, "p/a.go")}, NewText: []byte("x")}},
							Command:   &gobCommand{Title: "run", Command: "gopls.x", Arguments: []json.RawMessage{argument}},
						}},
					}},
				},
				"failed": {Err: "cannot read " + in(root, "p/c.go").Path()},
			},
		}
	}

	original := summary(a)
	stored := relocateSummary(original, a, sharedAnalysisRoot)
	if !reflect.DeepEqual(original, summary(a)) {
		t.Fatal("relocation changed its input")
	}
	if got := stored.Actions["printf"].Diagnostics[0].Location.URI; got != sharedAnalysisRoot+"/p/a.go" {
		t.Errorf("stored location = %s", got)
	}
	if data := analyzeSummaryCodec.Encode(stored); len(data) == 0 {
		t.Fatal("empty encoding")
	}

	got := relocateSummary(stored, sharedAnalysisRoot, b)
	if want := summary(b); !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", " ")
		wantJSON, _ := json.MarshalIndent(want, "", " ")
		t.Errorf("relocated summary:\n%s\nwant:\n%s", gotJSON, wantJSON)
	}
}
