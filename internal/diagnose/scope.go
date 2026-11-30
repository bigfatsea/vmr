package diagnose

import (
	"fmt"
	"io"
	"strings"

	"vmr/internal/config"
	"vmr/internal/fmtutil"
)

// providerScope is the set of provider entries one diagnose run covers
// (-provider). A name matches a provider entry by its own name or by its
// api_keys group name, so a group name selects every key expanded from it
// while "<group>-<label>" selects one. An unknown name is an error rather
// than an empty run that would read as "all clear". No names covers
// everything (selected == nil).
type providerScope struct {
	selected map[string]bool
}

func newProviderScope(cfg *config.Config, names []string) (*providerScope, error) {
	if len(names) == 0 {
		return &providerScope{}, nil
	}
	want := map[string]bool{}
	for _, n := range names {
		if !cfg.IsProviderName(n) {
			known := map[string]bool{}
			for _, p := range cfg.Providers {
				known[p.Name], known[p.GroupName()] = true, true
			}
			return nil, fmt.Errorf("unknown provider %q (known: %s)", n, strings.Join(fmtutil.SortedKeys(known), ", "))
		}
		want[n] = true
	}
	selected := map[string]bool{}
	for _, p := range cfg.Providers {
		if want[p.Name] || want[p.GroupName()] {
			selected[p.Name] = true
		}
		// Group-scoped check issues (a disabled api_keys group) name the
		// group; they belong in scope only when the whole group was asked for.
		if want[p.GroupName()] {
			selected[p.GroupName()] = true
		}
	}
	return &providerScope{selected: selected}, nil
}

// has reports whether provider (an expanded entry name as endpoints carry
// it, or a group name as group-scoped check issues carry it) is in scope.
func (s *providerScope) has(provider string) bool {
	return s.selected == nil || s.selected[provider]
}

// checkPhase runs the same consistency scan `vmr check` runs (missing
// api_key, a proxy contradiction that silently resolves to direct, a
// duplicate endpoint, …) — config that's structurally valid but
// operationally broken — and reports whether the network phases may run.
// A SeverityError issue skips Phase 2/3 entirely: there is no point dialing
// out to test connectivity for endpoints a human still needs to fix the
// declaration of first — see cfg.Check's doc comment. A SeverityWarning
// issue is still reported, but as StatusWarn, and never gates the network
// phases — it's a risk worth surfacing, not a broken config.
//
// Under a provider filter, an issue naming another provider is dropped
// before it can gate or fail anything: narrowing to one provider exists so
// a broken neighbour doesn't block diagnosing a healthy one. Provider-less
// issues (global, model-level, duplicate endpoint) always stay in scope.
func (s *providerScope) checkPhase(cfg *config.Config, progress io.Writer) ([]Result, bool) {
	var inScope []config.Issue
	for _, is := range cfg.Check() {
		if is.Provider == "" || s.has(is.Provider) {
			inScope = append(inScope, is)
		}
	}
	var results []Result
	for _, is := range inScope {
		target := "global"
		switch {
		case is.Field == "endpoint":
			target = fmt.Sprintf("model %s: %s", is.Model, is.Endpoint)
		case is.Provider != "":
			target = "provider " + is.Provider
		case is.Model != "":
			target = "model " + is.Model
		}
		status := StatusFail
		if is.Severity == config.SeverityWarning {
			status = StatusWarn
		}
		results = append(results, Result{Phase: "check", Target: target, Status: status, Detail: is.Message})
	}
	ok := !config.HasErrors(inScope)
	if !ok && progress != nil {
		// errCount, not len(inScope): a SeverityWarning issue riding
		// alongside a real error didn't cause this skip, so it shouldn't
		// inflate the count attributed to it.
		errCount := 0
		for _, is := range inScope {
			if is.Severity != config.SeverityWarning {
				errCount++
			}
		}
		fmt.Fprintf(progress, "Consistency check: %d issue(s) found — skipping Environment/Connectivity (real network I/O)\n", errCount)
	}
	return results, ok
}
