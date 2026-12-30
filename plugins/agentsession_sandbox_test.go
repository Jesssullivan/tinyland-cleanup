//go:build linux || darwin

package plugins

import (
	"os"
	"path/filepath"
	"testing"
)

// A package copy in a Bazel sandbox is links back into the base's own
// execroot. Anything else in a .claude folder there is kept as session data.
func TestSandboxPackageCopyIsNoSession(t *testing.T) {
	const real = "execroot/_main/bazel-out/k8-fastbuild/bin/node_modules/.aspect_rules_js/resolve@1.22.12/node_modules/resolve"
	const stash = "sandbox/sandbox_stash/TestRunner/7/execroot/_main/bazel-out/k8-fastbuild/bin/t.sh.runfiles/_main/node_modules/resolve"
	link := func(t *testing.T, target, at string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, at); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		change  func(t *testing.T, base, pkg string)
		session bool
	}{
		"links into the execroot": {change: func(*testing.T, string, string) {}},
		"an output base with no server directory": {change: func(t *testing.T, base, _ string) {
			if err := os.Remove(filepath.Join(base, "server")); err != nil {
				t.Fatal(err)
			}
		}},
		"a regular file inside": {change: func(t *testing.T, _, pkg string) {
			bbWrite(t, filepath.Join(pkg, ".claude", "notes.md"), 8)
		}, session: true},
		"a transcript inside": {change: func(t *testing.T, base, pkg string) {
			link(t, filepath.Join(base, real, ".claude", "r.jsonl"), filepath.Join(pkg, ".claude", "r.jsonl"))
		}, session: true},
		"a link out of the base": {change: func(t *testing.T, _, pkg string) {
			link(t, "/home/x/node_modules/resolve/.claude/extra", filepath.Join(pkg, ".claude", "extra"))
		}, session: true},
		"a link to another file": {change: func(t *testing.T, base, pkg string) {
			link(t, filepath.Join(base, real, "index.js"), filepath.Join(pkg, ".claude", "extra"))
		}, session: true},
		"a relative link": {change: func(t *testing.T, _, pkg string) {
			link(t, "../../node_modules/resolve/.claude/extra", filepath.Join(pkg, ".claude", "extra"))
		}, session: true},
		"a clone": {change: func(t *testing.T, _, pkg string) {
			bbWrite(t, filepath.Join(pkg, ".git", "HEAD"), 8)
		}, session: true},
		"no output base above": {change: func(t *testing.T, base, _ string) {
			if err := os.Remove(filepath.Join(base, "lock")); err != nil {
				t.Fatal(err)
			}
		}, session: true},
	} {
		t.Run(name, func(t *testing.T) {
			base := filepath.Join(resolvedOrSelf(t.TempDir()), "out")
			for _, d := range []string{"execroot", "external", "server"} {
				if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			bbWrite(t, filepath.Join(base, "lock"), 0)
			bbWrite(t, filepath.Join(base, "DO_NOT_BUILD_HERE"), 8)
			pkg := filepath.Join(base, stash)
			for _, f := range []string{"package.json", ".claude/settings.local.json"} {
				link(t, filepath.Join(base, real, f), filepath.Join(pkg, f))
			}
			tc.change(t, base, pkg)
			if got := isAgentSessionDir(filepath.Join(pkg, ".claude")); got != tc.session {
				t.Fatalf("isAgentSessionDir = %t, want %t", got, tc.session)
			}
			// agent_session.keep_sandbox_package_links keeps every such tree.
			KeepSandboxPackageLinks(true)
			defer KeepSandboxPackageLinks(false)
			if !isAgentSessionDir(filepath.Join(pkg, ".claude")) {
				t.Fatal("the setting did not keep it")
			}
		})
	}
}
