//go:build linux

package plugins

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jesssullivan/tinyland-cleanup/config"
)

// sessionArgs is the command line of tailscaled's process of an SSH session with
// these last arguments.
func sessionArgs(last ...string) string {
	return strings.TrimSuffix(tailscaledShell, "--shell\x00") + strings.Join(last, "\x00") + "\x00"
}

// sftpArgs is how tailscaled 1.94 to 1.106 starts a session for sftp and scp.
var sftpArgs = sessionArgs("--sftp", "--cmd=/usr/sbin/tailscaled be-child sftp")

const (
	serves  = "it serves files to an SFTP client"
	unknown = "its command line shows no shell or command session"
	noArgs  = "its command line is unreadable"
)

func TestTailscaledsJobIsReadFromItsCommandLine(t *testing.T) {
	for name, tc := range map[string]struct{ args, want string }{
		"a shell":                     {tailscaledShell, ""},
		"a command":                   {sessionArgs("--cmd=make all"), ""},
		"a command that names sftp":   {sessionArgs("--cmd=echo --sftp\n--sftp"), ""},
		"a shell with an environment": {sessionArgs("--shell", "--env-fd=3"), ""},
		"sftp off":                    {sessionArgs("--sftp=false", "--shell"), ""},

		"sftp":                         {sftpArgs, serves},
		"sftp as the last argument":    {sessionArgs("--cmd=x", "--sftp"), serves},
		"sftp with one dash":           {sessionArgs("-sftp", "--cmd=x"), serves},
		"sftp=true":                    {sessionArgs("--sftp=true", "--cmd=x"), serves},
		"sftp=1 with one dash":         {sessionArgs("-sftp=1", "--cmd=x"), serves},
		"sftp with a value of no kind": {sessionArgs("--sftp=maybe", "--cmd=x"), serves},
		"sftp beside a shell":          {sessionArgs("--shell", "--sftp"), serves},
		"sftp turned off later":        {sessionArgs("--sftp", "--sftp=false", "--shell"), serves},

		"no job":                      {sessionArgs("--debug-test"), unknown},
		"an empty command":            {sessionArgs("--cmd="), unknown},
		"a shell turned off":          {sessionArgs("--shell=false"), unknown},
		"an argument that is no flag": {sessionArgs("--shell", "x", "--sftp=false"), unknown},
		"the end of the flags":        {sessionArgs("--shell", "--", "--sftp"), unknown},
		"the sftp child":              {"/usr/sbin/tailscaled\x00be-child\x00sftp\x00", unknown},
		"a forwarding child":          {"/usr/sbin/tailscaled\x00be-child\x00ssh-fwd\x00--op=dial\x00--shell\x00", unknown},
		"the daemon":                  {"/usr/sbin/tailscaled\x00--state=x\x00--port=41641\x00", unknown},
		"one argument":                {"tailscaled\x00", unknown},
		"none":                        {"", noArgs},
	} {
		dir := t.TempDir()
		for file, body := range map[string]string{"cmdline": tc.args, "stat": "5000 (tailscaled) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 9000 0 0\n"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := procTailscaledJobDoubt(dir); (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	if got := procTailscaledJobDoubt(t.TempDir()); !strings.Contains(got, noArgs) {
		t.Errorf("no command line file: %q", got)
	}
}

// sshLanes are all lanes that pass an SSH session process unread, each with its
// own scan options and names on its list.
func sshLanes(names ...string) map[string]func(ctx context.Context, f *managerFixture) string {
	cfg := config.DefaultConfig()
	scan := func(opts bbActivityOptions) func(context.Context, *managerFixture) string {
		opts.OKComms = names
		return func(ctx context.Context, f *managerFixture) string { return f.scan(ctx, opts).complete() }
	}
	return map[string]func(context.Context, *managerFixture) string{
		"bazel_bases, bazel repository contents and nix pin expiry": scan(bbActivityOptions{SkipSSHDSessions: true}),
		"retention":                  scan((&RetentionPlugin{goos: PlatformLinux}).activityOptions(cfg, nil)),
		"home_lanes and shm_scratch": scan(bbActivityOptions{}),
		"dev_artifacts temp": func(ctx context.Context, f *managerFixture) string {
			_, err := temporaryRootActivityFromProc(ctx, f.tree.dir, []string{f.t.TempDir()}, f.t.TempDir(), names, nil)
			return errText(err)
		},
		"nix GC roots": func(ctx context.Context, f *managerFixture) string {
			previous := tempProcRoot
			tempProcRoot = f.tree.dir
			defer func() { tempProcRoot = previous }()
			_, err := nixLiveCwds(ctx, names, nil)
			return errText(err)
		},
	}
}

// An SSH server that serves files in its own process shows the inventory nothing
// of a copy that runs. A shell session beside it must still pass, or every cycle
// refuses while someone is logged in.
func TestEveryLaneRefusesAnSSHProcessThatServesFiles(t *testing.T) {
	names := []string{"tailscaled", "sshd-session", "sshd"}
	tailscaled := func(args string) func(f *managerFixture) {
		return func(f *managerFixture) {
			f.denied = append(f.denied, f.tree.addTailscaled(5000, f.uid, ""), f.tree.addTailscaled(5100, f.uid, ""))
			f.write("5100/cmdline", args)
			denyProcReads(f.t, f.denied, f.denied)
		}
	}
	// login is one connection to sshd: its root monitor and the session process.
	login := func(comm string) func(f *managerFixture) {
		return func(f *managerFixture) {
			addStatusProc(f.tree, 1, 0, "systemd", 0)
			addStatusProc(f.tree, 2146, 1, "sshd", 0)
			addStatusProc(f.tree, 3000, 2146, comm, 0)
			f.hidden(3001, 3000, comm, managerScope, 9000)
		}
	}
	// child is a process that the session process forked.
	child := func(comm, name string) func(f *managerFixture) {
		return func(f *managerFixture) {
			login(comm)(f)
			f.hidden(3002, 3001, name, managerScope, 9001)
		}
	}
	for name, tc := range map[string]struct {
		change func(f *managerFixture)
		want   string // "" passes
	}{
		"tailscaled: a shell":                  {tailscaled(tailscaledShell), ""},
		"tailscaled: a command":                {tailscaled(sessionArgs("--cmd=git status")), ""},
		"tailscaled: sftp":                     {tailscaled(sftpArgs), "pid 5100 (tailscaled)|" + serves},
		"tailscaled: an unknown job":           {tailscaled("tailscaled\x00be-child\x00ssh-fwd\x00"), "pid 5100 (tailscaled)|" + unknown},
		"sshd: a login":                        {login("sshd-session"), ""},
		"sshd before 9.8: a login":             {login("sshd"), ""},
		"sshd: internal-sftp":                  {child("sshd-session", "sshd-session"), "pid 3002 (sshd-session)|its parent, pid 3001 (sshd-session), is itself a process of the session"},
		"sshd before 9.8: internal-sftp":       {child("sshd", "sshd"), "pid 3002 (sshd)|its parent, pid 3001 (sshd), is itself a process of the session"},
		"sshd: the external sftp-server":       {child("sshd-session", "sftp-server"), "pid 3002 (sftp-server)"},
		"a process that calls itself sshd":     {func(f *managerFixture) { f.hidden(3002, 2804, "sshd", managerScope, 9001) }, "pid 3002 (sshd)|pid 2804 (systemd) above it has uids"},
		"an orphan that calls itself so":       {func(f *managerFixture) { f.hidden(3002, 1, "sshd-session", managerScope, 9001) }, "pid 3002 (sshd-session)|its parent has ended"},
		"a login whose start time is not read": {func(f *managerFixture) { login("sshd-session")(f); f.write("3001/stat", "3001 (sshd-session) S 1\n") }, "pid 3001 (sshd-session)|its start time is unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			for lane, refuses := range sshLanes(names...) {
				if strings.HasPrefix(name, "a login whose start") && !strings.HasPrefix(lane, "home_lanes") {
					continue // the other rule of bazel_bases and retention asks no start time
				}
				f := newManagerFixture(t)
				tc.change(f)
				why := refuses(context.Background(), f)
				if tc.want == "" && why != "" || tc.want != "" && why == "" {
					t.Errorf("%s: refusal %q, want %q", lane, why, tc.want)
				}
				for _, want := range strings.Split(tc.want, "|") {
					if !strings.Contains(why, want) {
						t.Errorf("%s: refusal %q lacks %q", lane, why, want)
					}
				}
			}
		})
	}
	// Without a list entry the lanes that take a login on its proof name the pid
	// and the reason too.
	f := newManagerFixture(t)
	child("sshd-session", "sshd-session")(f)
	why := f.scan(context.Background(), bbActivityOptions{SkipSSHDSessions: true}).complete()
	if !strings.Contains(why, "pid 3002 (sshd-session)") || !strings.Contains(why, "is itself a process of the session") || strings.Contains(why, "pid 3001 (sshd-session) in") {
		t.Errorf("no list: refusal %q", why)
	}
}

// A session that ends has an empty command line before it is gone. It passed, so
// it may not refuse the cycle then. A listed login is looked at again too.
func TestAnSSHSessionThatEndsDuringTheScanPasses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *managerFixture)
		want   string
	}{
		"tailscaled ends":      {func(f *managerFixture) { f.write("5000/cmdline", "") }, ""},
		"sshd's monitor ends":  {func(f *managerFixture) { _ = os.RemoveAll(filepath.Join(f.tree.dir, "3000")) }, "pid 3001 passed as the session process of an sshd login and no longer does"},
		"sshd's pid is reused": {func(f *managerFixture) { f.start(3001, "sshd-session", 9500) }, "its start time changed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newManagerFixture(t)
			f.denied = append(f.denied, f.tree.addTailscaled(5000, f.uid, ""))
			addStatusProc(f.tree, 2146, 1, "sshd", 0)
			addStatusProc(f.tree, 3000, 2146, "sshd-session", 0)
			f.hidden(3001, 3000, "sshd-session", managerScope, 9000)
			f.onAsk = func(n int) {
				if n == 2 {
					tc.change(f)
				}
			}
			why := f.scan(context.Background(), bbActivityOptions{OKComms: []string{"tailscaled", "sshd-session"}}).complete()
			if (why == "") != (tc.want == "") || !strings.Contains(why, tc.want) {
				t.Fatalf("refusal %q, want %q", why, tc.want)
			}
		})
	}
}

// A tree in the middle of a copy stays, and its row names the server's pid. An
// idle one goes past a shell, and its row names that pid as unread.
func TestBazelBasesRowNamesTheSSHProcess(t *testing.T) {
	previous := askUserManager
	t.Cleanup(func() { askUserManager = previous })
	for name, tc := range map[string]struct {
		args string
		want string
		gone bool
	}{
		"sftp":  {sftpArgs, "pid 5000 (tailscaled) fd unreadable: open", false},
		"shell": {tailscaledShell, "nothing open in any process read, lock free, unread SSH session pids [5000]", true},
	} {
		t.Run(name, func(t *testing.T) {
			procRoundDelayForTest(t)
			uid := os.Geteuid()
			tree := newFakeProcTree(t)
			session := tree.addTailscaled(5000, uid, "")
			if err := os.WriteFile(filepath.Join(session, "cmdline"), []byte(tc.args), 0o600); err != nil {
				t.Fatal(err)
			}
			denyProcReads(t, []string{session}, []string{session})
			f := newBBFixture(t)
			f.cfg.BazelBases.UninspectableOKComms = []string{"tailscaled"}
			useFixtureProc(f, tree, uid)
			base := filepath.Join(f.root, "a", "out")
			bbMakeBase(t, base, 4096, 30*time.Hour)
			cycle := f.run()
			if bbExists(base) == tc.gone || len(cycle.Rows) != 1 {
				t.Fatalf("removed %d, rows %d, refusal %q", cycle.Removed, len(cycle.Rows), cycle.Refusal)
			}
			row := cycle.Rows[0]
			if !strings.Contains(row.Reason, tc.want) || !tc.gone && !strings.Contains(row.Reason, serves) {
				t.Errorf("reason %q lacks %q", row.Reason, tc.want)
			}
			if tc.gone != slices.Equal(cycle.InventorySkippedPIDs, []int{5000}) {
				t.Errorf("the cycle lists %v", cycle.InventorySkippedPIDs)
			}
		})
	}
}
