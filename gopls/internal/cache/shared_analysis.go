package cache

// Sharing of analysis results between worktrees, for goplsd (#341).
//
// The analysis cache key includes the package key, and so the absolute paths
// of the package's files. For a package that type checking may share (see
// shared.go), the key uses the shared package key instead, together with the
// relative names of the package's other and ignored files. The stored
// summary names files under the view's folder relative to a placeholder
// root, and each worktree reads it back under its own folder.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/internal/event"
)

// sharedAnalysisRoot is the folder that stored shared summaries are
// relative to. It is not a valid file URI, so it cannot name a real folder.
const sharedAnalysisRoot = protocol.DocumentURI("goplsd-shared-root:")

// sharedAnalysisPath stands for the folder's path in messages.
const sharedAnalysisPath = "\x00goplsd-shared-root\x00"

// sharedAnalysisFolder reports the folder that the package's analysis
// results are relative to, if they may be shared with other worktrees.
func (an *analysisNode) sharedAnalysisFolder() (protocol.DocumentURI, bool) {
	ph := an.ph
	if !sharing.enabled.Load() || !ph.shareable || ph.shareRoot == "" {
		return "", false
	}
	prefix := string(ph.shareRoot) + "/"
	for _, files := range [][]protocol.DocumentURI{ph.mp.OtherFiles, ph.mp.IgnoredFiles} {
		for _, uri := range files {
			if !strings.HasPrefix(string(uri), prefix) {
				return "", false
			}
		}
	}
	return ph.shareRoot, true
}

// writeSharedPackage writes the location-independent identity of the
// package that root's analysis results describe.
func (an *analysisNode) writeSharedPackage(w io.Writer, root protocol.DocumentURI) {
	prefix := string(root) + "/"
	fmt.Fprintf(w, "shared package: %x\n", an.ph.sharedKey)
	fmt.Fprintf(w, "other files: %d\n", len(an.ph.mp.OtherFiles))
	for _, uri := range an.ph.mp.OtherFiles {
		fmt.Fprintln(w, strings.TrimPrefix(string(uri), prefix))
	}
	fmt.Fprintf(w, "ignored files: %d\n", len(an.ph.mp.IgnoredFiles))
	for _, uri := range an.ph.mp.IgnoredFiles {
		fmt.Fprintln(w, strings.TrimPrefix(string(uri), prefix))
	}
}

// writeClosure writes the identity of a package that is not relocated.
//
// The package key covers only the dependencies that type references reach
// from the package, and the reached set depends on which package handles
// are evaluated together: the same module-cache package gets different
// keys in different worktrees, and its analysis runs again in each. The
// shared key of a package that cannot be relocated covers its absolute
// inputs and all its dependencies, and does not vary that way.
func (an *analysisNode) writeClosure(w io.Writer) {
	fmt.Fprintf(w, "package closure: %x\n", an.ph.sharedKey)
}

// residentSummary requires both a valid key from this snapshot and the
// immutable value for that key. Cloning a snapshot drops both analysis keys
// for each affected package and reverse dependency. The sets of analyzers
// run on a requested root and on a dependency have distinct keys.
func (s *Snapshot) residentSummary(an *analysisNode, root bool) *analyzeSummary {
	if !sharing.enabled.Load() {
		return nil
	}
	s.mu.Lock()
	keys := s.factyAnalysisKeys
	if root {
		keys = s.fullAnalysisKeys
	}
	key, found := keys.Get(an.ph.mp.ID)
	s.mu.Unlock()
	if !found {
		return nil
	}
	if folder, shared := an.sharedAnalysisFolder(); shared {
		if summary, ok := filecache.GetMemory("analysis-shared", key, analyzeSummaryCodec.Decode); ok {
			return relocateSummary(summary, sharedAnalysisRoot, folder)
		}
		return nil
	}
	summary, _ := filecache.GetMemory("analysis", key, analyzeSummaryCodec.Decode)
	return summary
}

// runShared coalesces disk reads as well as computation. Relocatable
// summaries use a distinct key and a placeholder for the checkout. Other
// summaries, including module dependencies, keep their original paths.
func (an *analysisNode) runShared(ctx context.Context, key file.Hash) (*analyzeSummary, error) {
	root, relocate := an.sharedAnalysisFolder()
	kind := "analysis"
	if relocate {
		kind = "analysis-shared"
	}
	stored, ok := filecache.GetMemory(kind, key, analyzeSummaryCodec.Decode)
	if ok {
		sharing.analysisHits.Add(1)
	} else {
		// An edit can cancel a caller while another needs the same
		// dependency. Syntax and imports stay in the original batch.
		track := !an.ph.shareable && len(an.preds) > 0
		var err error
		stored, err = inFlightAnalyses.getWithDemand(ctx, key, track, func(ctx context.Context) (*analyzeSummary, error) {
			// A previous computation may have finished between the
			// memory lookup and our acquisition of the future.
			if summary, ok := filecache.GetOrFatal(kind, key, analyzeSummaryCodec.Decode); ok {
				sharing.analysisHits.Add(1)
				return summary, nil
			}
			summary, err := an.batch.parseCache.analysisSlots.run(ctx, an.run)
			if err != nil {
				return nil, err
			}
			if relocate {
				summary = relocateSummary(summary, root, sharedAnalysisRoot)
			}
			// Publish before releasing the future. A backlog of writes
			// must not leave the next caller with neither the result
			// nor a computation it can join.
			persist := filecache.PrepareSet(kind, key, analyzeSummaryCodec.Encode(summary))
			go func() {
				cacheLimit <- unit{}
				defer func() { <-cacheLimit }()
				if err := persist(); err != nil {
					event.Error(ctx, "internal error updating shared analysis cache", err)
				}
			}()
			return summary, nil
		})
		if err != nil {
			return nil, err
		}
	}
	if relocate {
		return relocateSummary(stored, sharedAnalysisRoot, root), nil
	}
	return stored, nil
}

// Each analysis already limits its own fan-out, but multiple worktrees
// can each fill the machine. A package starts only after its dependencies
// finish. Wait for a slot inside the shared future, after both cache misses,
// so hits and waiters for the same package never occupy one.
type analysisSlots chan unit

func (slots analysisSlots) run(ctx context.Context, start func(context.Context) (*analyzeSummary, error)) (*analyzeSummary, error) {
	if slots != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case slots <- unit{}:
		}
		defer func() { <-slots }()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return start(ctx)
}

// relocateSummary returns a copy of s that names the files under folder
// from by the same relative names under folder to. Facts are not copied:
// they identify objects by package and object path, not by file.
func relocateSummary(s *analyzeSummary, from, to protocol.DocumentURI) *analyzeSummary {
	r := newRelocation(from, to)
	actions := make(actionMap, len(s.Actions))
	for name, action := range s.Actions {
		copied := *action
		copied.Err = r.text(action.Err)
		if action.Diagnostics != nil {
			copied.Diagnostics = make([]gobDiagnostic, len(action.Diagnostics))
			for i, diag := range action.Diagnostics {
				copied.Diagnostics[i] = r.diagnostic(diag)
			}
		}
		actions[name] = &copied
	}
	return &analyzeSummary{Compiles: s.Compiles, Actions: actions}
}

// A relocation renames URIs and paths under one folder to another.
type relocation struct {
	fromURI, toURI   string
	fromPath, toPath string
}

func newRelocation(from, to protocol.DocumentURI) relocation {
	return relocation{
		fromURI: string(from), toURI: string(to),
		fromPath: folderPath(from), toPath: folderPath(to),
	}
}

func folderPath(folder protocol.DocumentURI) string {
	if folder == sharedAnalysisRoot {
		return sharedAnalysisPath
	}
	return folder.Path()
}

func (r relocation) uri(uri protocol.DocumentURI) protocol.DocumentURI {
	if rest, ok := strings.CutPrefix(string(uri), r.fromURI); ok && (rest == "" || rest[0] == '/') {
		return protocol.DocumentURI(r.toURI + rest)
	}
	return uri
}

func (r relocation) location(loc protocol.Location) protocol.Location {
	loc.URI = r.uri(loc.URI)
	return loc
}

// text renames the folder where a message names a file below it.
func (r relocation) text(s string) string {
	for _, sep := range []string{"/", `\`} {
		s = strings.ReplaceAll(s, r.fromURI+sep, r.toURI+sep)
		s = strings.ReplaceAll(s, r.fromPath+sep, r.toPath+sep)
	}
	return s
}

func (r relocation) diagnostic(diag gobDiagnostic) gobDiagnostic {
	diag.Location = r.location(diag.Location)
	diag.Message = r.text(diag.Message)
	if diag.Related != nil {
		related := make([]gobRelatedInformation, len(diag.Related))
		for i, info := range diag.Related {
			related[i] = gobRelatedInformation{Location: r.location(info.Location), Message: r.text(info.Message)}
		}
		diag.Related = related
	}
	if diag.SuggestedFixes != nil {
		fixes := make([]gobSuggestedFix, len(diag.SuggestedFixes))
		for i, fix := range diag.SuggestedFixes {
			fix.Message = r.text(fix.Message)
			if fix.TextEdits != nil {
				edits := make([]gobTextEdit, len(fix.TextEdits))
				for j, edit := range fix.TextEdits {
					edits[j] = gobTextEdit{Location: r.location(edit.Location), NewText: edit.NewText}
				}
				fix.TextEdits = edits
			}
			if fix.Command != nil {
				command := *fix.Command
				command.Title = r.text(command.Title)
				command.Arguments = make([]json.RawMessage, len(fix.Command.Arguments))
				for j, arg := range fix.Command.Arguments {
					command.Arguments[j] = r.json(arg)
				}
				fix.Command = &command
			}
			fixes[i] = fix
		}
		diag.SuggestedFixes = fixes
	}
	return diag
}

// json renames the folder in a command argument. JSON escapes a backslash,
// so a Windows path appears with doubled separators.
func (r relocation) json(arg json.RawMessage) json.RawMessage {
	if !bytes.Contains(arg, []byte(r.fromURI)) && !bytes.Contains(arg, []byte(jsonText(r.fromPath))) {
		return arg
	}
	s := r.text(string(arg))
	s = strings.ReplaceAll(s, jsonText(r.fromPath)+`\\`, jsonText(r.toPath)+`\\`)
	return json.RawMessage(s)
}

// jsonText returns s as it appears inside a JSON string.
func jsonText(s string) string {
	data, _ := json.Marshal(s)
	return string(data[1 : len(data)-1])
}
