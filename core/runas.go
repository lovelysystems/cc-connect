//go:build !windows

// Package core — runas.go provides the spawn-as-different-Unix-user primitive
// used when a project sets `run_as_user` in config.toml.
//
// # Mechanism
//
// We intentionally spawn via:
//
//	sudo -n -iu <target-user> -- <command> [args...]
//
// The flags are load-bearing and should NOT be "simplified":
//
//   - -n (non-interactive): never prompt for a password. If passwordless
//     sudo to the target user is not configured, fail loudly instead of
//     hanging on a prompt that nobody will ever see.
//
//   - -i (simulate initial login): run the target user's full login shell,
//     loading their ~/.profile / ~/.bashrc, setting HOME to their home
//     directory, and clearing the supervisor's environment. This is what
//     makes the spawned process a "real session as that user" — their
//     ~/.claude/settings.json, their PGSSL certs, their plugin state.
//
//   - -u <target-user>: the target uid. Must be a specific username; the
//     sudoers rule that allows this should be scoped to this user only,
//     not ALL.
//
//   - -- : end of sudo options. Everything after this is the command to run
//     as the target user. Prevents an argv element that starts with "-"
//     from being reinterpreted as a sudo flag.
//
// Alternatives that are NOT used, with reasons:
//
//   - setuid(): loses the target user's shell profile entirely. No
//     ~/.bashrc, no ~/.profile, no login env. Also has to be done before
//     exec, which means the supervisor process needs CAP_SETUID or to be
//     running as root — strictly worse than sudo on both fronts.
//
//   - su - <target>: interactive-only on many distros (no -c equivalent
//     for a non-shell argv), and it consults PAM differently from sudo,
//     making the "passwordless" surface harder to reason about.
//
//   - sudo -u <target> (without -i): preserves the supervisor's cwd and
//     most of its environment. This leaks the supervisor's HOME and any
//     unset-by-default env vars, which defeats the isolation story.
//
// # Environment handling
//
// When RunAsUser is set, the supervisor's environment is NOT forwarded to
// the target user. Only variables on the explicit allowlist are passed
// through via `sudo --preserve-env=VAR1,VAR2`. The default allowlist is
// intentionally minimal; anything else should live in the target user's
// own shell profile or ~/.claude/settings.json.
package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// currentUsername returns the current Unix login name, or "" if it can't
// be determined. Used by runas_check.go when building example sudoers
// snippets in error messages.
func currentUsername() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}

// RunAsChdirEnv carries the intended working directory across the sudo -i
// boundary. sudo -i simulates an initial login and runs the command from the
// target user's HOME, which silently overrides the supervisor's cmd.Dir. The
// spawned command therefore re-establishes the intended cwd by chdir-ing to
// this value before exec-ing the real binary. It travels via the environment
// (not argv), which sudo -i re-quotes for the login shell; see the known gap
// in BuildSpawnCommand. Callers set it on cmd.Env when SpawnOptions.WorkDir is
// non-empty; BuildSpawnCommand adds it to the --preserve-env allowlist.
const RunAsChdirEnv = "CC_RUNAS_CHDIR"

// DefaultEnvAllowlist is the minimal env preserved across the sudo
// boundary: the locale and terminal, and the CC_* variables the agent needs
// to find the API socket and call the cc-connect CLI back for its own
// project and session. Deliberately excluded:
//   - HOME / USER / LOGNAME / SHELL — sudo -i overrides them
//   - PWD — sudo -i overrides cmd.Dir, so the intended cwd is re-applied
//     inside the spawn via RunAsChdirEnv (see BuildSpawnCommand)
//   - PATH — sudo -i builds it from the target user's /etc/profile +
//     ~/.profile. Preserving the supervisor's PATH would (a) leak
//     supervisor work directories into the isolated session and
//     (b) defeat the whole point of -i by overriding the login shell's
//     PATH. If the target user needs specific binaries on PATH, put
//     them in the system PATH (e.g. /usr/local/bin symlinks) or in
//     the target user's own shell profile.
//   - anything secret
var DefaultEnvAllowlist = []string{
	"CC_DATA_DIR",
	"CC_PROJECT",
	"CC_SESSION_KEY",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"LC_MESSAGES",
	"TERM",
}

// SpawnOptions controls how a command is spawned. Zero value = legacy
// supervisor-user spawn. Non-empty RunAsUser triggers sudo wrapping.
type SpawnOptions struct {
	RunAsUser    string
	EnvAllowlist []string // extends DefaultEnvAllowlist, not a replacement
	// WorkDir is the directory the spawned command should run in. Under
	// sudo -i (IsolationMode) cmd.Dir is ignored because -i chdirs to the
	// target user's HOME, so when WorkDir is set BuildSpawnCommand wraps the
	// command to chdir into it via RunAsChdirEnv. Empty = leave cwd to -i.
	WorkDir string
}

func (o SpawnOptions) IsolationMode() bool {
	return o.RunAsUser != ""
}

func (o SpawnOptions) mergedAllowlist() []string {
	seen := make(map[string]struct{}, len(DefaultEnvAllowlist)+len(o.EnvAllowlist)+1)
	for _, v := range DefaultEnvAllowlist {
		seen[v] = struct{}{}
	}
	if o.WorkDir != "" {
		// The re-chdir wrapper needs this env var to survive --preserve-env.
		seen[RunAsChdirEnv] = struct{}{}
	}
	for _, v := range o.EnvAllowlist {
		if v == "" {
			continue
		}
		seen[v] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// BuildSpawnCommand returns an *exec.Cmd that either invokes name/args
// directly (legacy) or wraps them in `sudo -n -iu <user> --preserve-env=... -- name args...`.
//
// Does NOT run the per-spawn re-check — callers should invoke
// VerifyRunAsUserCheap immediately before Start() so a sudoers edit
// between startup preflight and spawn is caught.
func BuildSpawnCommand(ctx context.Context, opts SpawnOptions, name string, args ...string) *exec.Cmd {
	if !opts.IsolationMode() {
		return exec.CommandContext(ctx, name, args...)
	}
	sudoArgs := []string{
		"-n",
		"-iu", opts.RunAsUser,
		"--preserve-env=" + strings.Join(opts.mergedAllowlist(), ","),
		"--",
	}
	if opts.WorkDir != "" {
		// sudo -i runs the command from the target user's HOME, overriding
		// cmd.Dir, so the agent would otherwise start in the wrong directory
		// (e.g. ignoring a multi-workspace binding). Re-establish the intended
		// cwd inside the spawn. The path travels in $CC_RUNAS_CHDIR (a
		// preserved env var, set by the caller) rather than argv.
		// Known gap: sudo -i leaves '$' unescaped, so the login shell expands
		// "$CC_RUNAS_CHDIR" outside quotes; a dash login shell splits a path
		// with spaces and the spawn fails. "${CC_RUNAS_CHDIR}" reaches the
		// inner sh intact.
		sudoArgs = append(sudoArgs,
			"/bin/sh", "-c", "cd \"$"+RunAsChdirEnv+"\" || exit 1; exec \"$@\"", "sh", name)
	} else {
		sudoArgs = append(sudoArgs, name)
	}
	sudoArgs = append(sudoArgs, args...)
	return exec.CommandContext(ctx, "sudo", sudoArgs...)
}

// Environment variables that carry WriteFileAsUser's destination across sudo.
const (
	runAsWriteDirEnv  = "CC_RUNAS_WRITE_DIR"
	runAsWritePathEnv = "CC_RUNAS_WRITE_PATH"
)

// runAsWriteExistsCode is the exit status writeAsUserScript returns when the
// destination name is already taken.
const runAsWriteExistsCode = 17

// writeAsUserScript creates the destination's parent dirs and the destination
// itself from stdin, refusing a name that already exists. sudo -i joins argv
// into one string for the login shell, so the script stays on one line and
// reads its variables only as "${NAME}".
var writeAsUserScript = `mkdir -p -- "${` + runAsWriteDirEnv + `}" || exit 1; ` +
	`if [ -e "${` + runAsWritePathEnv + `}" ] || [ -L "${` + runAsWritePathEnv + `}" ]; then exit ` +
	fmt.Sprint(runAsWriteExistsCode) + `; fi; ` +
	`set -C; : > "${` + runAsWritePathEnv + `}" || exit 1; ` +
	`cat >> "${` + runAsWritePathEnv + `}" || { rm -f -- "${` + runAsWritePathEnv + `}"; exit 1; }`

// WriteFileAsUser creates path with data as opts.RunAsUser, making missing
// parent directories, and gives up after 30s. It never replaces an existing
// name: when path exists the error matches fs.ErrExist. The supervisor itself
// opens nothing on the path, so a symlink planted along it reaches only what
// the target user can already write.
func WriteFileAsUser(ctx context.Context, opts SpawnOptions, path string, data []byte) error {
	if !opts.IsolationMode() {
		return errors.New("WriteFileAsUser: run_as_user is not set")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("write as %q: %w", opts.RunAsUser, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := VerifyRunAsUserCheap(ctx, ExecSudoRunner{}, opts.RunAsUser); err != nil {
		return fmt.Errorf("write as %q refused: %w", opts.RunAsUser, err)
	}
	opts.WorkDir = ""
	opts.EnvAllowlist = append(append([]string(nil), opts.EnvAllowlist...), runAsWriteDirEnv, runAsWritePathEnv)
	cmd := BuildSpawnCommand(ctx, opts, "/bin/sh", "-c", writeAsUserScript)
	cmd.Env = FilterEnvForSpawn(MergeEnv(os.Environ(), []string{
		runAsWriteDirEnv + "=" + filepath.Dir(absPath),
		runAsWritePathEnv + "=" + absPath,
	}), opts)
	// sudo relays SIGTERM but not SIGKILL. WaitDelay ends Wait when a child
	// still holds stderr after sudo is gone.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == runAsWriteExistsCode {
			return fmt.Errorf("write %s as %q: %w", absPath, opts.RunAsUser, fs.ErrExist)
		}
		return fmt.Errorf("write %s as %q: %w: %s", absPath, opts.RunAsUser, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Environment variables that carry RemoveOldFilesAsUser's arguments across sudo.
const (
	runAsSweepDirEnv  = "CC_RUNAS_SWEEP_DIR"
	runAsSweepMinsEnv = "CC_RUNAS_SWEEP_MINS"
)

// removeOldFilesAsUserScript deletes the regular files under the directory
// last modified more than the given minutes ago, printing each one it deleted,
// then the directories that leaves empty. find follows no symlinks. One line,
// "${NAME}" only, for the same sudo -i reason as writeAsUserScript.
var removeOldFilesAsUserScript = `[ -d "${` + runAsSweepDirEnv + `}" ] || exit 0; ` +
	`find "${` + runAsSweepDirEnv + `}" -mindepth 1 -type f -mmin +"${` + runAsSweepMinsEnv + `}" -delete -print; ` +
	`rc=$?; find "${` + runAsSweepDirEnv + `}" -mindepth 1 -type d -empty -delete; exit $rc`

// RemoveOldFilesAsUser deletes, as opts.RunAsUser, the regular files under dir
// last modified more than age ago and the directories that leaves empty, and
// returns how many files it deleted. A missing dir is not an error. The
// supervisor itself opens nothing under dir, so a symlink planted in it reaches
// only what the target user can already delete.
func RemoveOldFilesAsUser(ctx context.Context, opts SpawnOptions, dir string, age time.Duration) (int, error) {
	if !opts.IsolationMode() {
		return 0, errors.New("RemoveOldFilesAsUser: run_as_user is not set")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return 0, fmt.Errorf("remove old files as %q: %w", opts.RunAsUser, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := VerifyRunAsUserCheap(ctx, ExecSudoRunner{}, opts.RunAsUser); err != nil {
		return 0, fmt.Errorf("remove old files as %q refused: %w", opts.RunAsUser, err)
	}
	opts.WorkDir = ""
	opts.EnvAllowlist = append(append([]string(nil), opts.EnvAllowlist...), runAsSweepDirEnv, runAsSweepMinsEnv)
	cmd := BuildSpawnCommand(ctx, opts, "/bin/sh", "-c", removeOldFilesAsUserScript)
	cmd.Env = FilterEnvForSpawn(MergeEnv(os.Environ(), []string{
		runAsSweepDirEnv + "=" + absDir,
		runAsSweepMinsEnv + "=" + fmt.Sprint(int64(age/time.Minute)),
	}), opts)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	// find prints each deleted path; a login shell may print lines of its own.
	removed := 0
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.HasPrefix(line, absDir+string(filepath.Separator)) {
			removed++
		}
	}
	if runErr != nil {
		return removed, fmt.Errorf("remove old files in %s as %q: %w: %s", absDir, opts.RunAsUser, runErr, strings.TrimSpace(stderr.String()))
	}
	return removed, nil
}

// Environment variables that carry a project command across sudo.
const (
	projectCmdShellEnv = "CC_RUNAS_CMD_SHELL"
	projectCmdFlagEnv  = "CC_RUNAS_CMD_FLAG"
	projectCmdTextEnv  = "CC_RUNAS_CMD"
	projectCmdDirEnv   = "CC_RUNAS_CMD_DIR"
)

// projectCommandScript runs the command in the project command variables as
// the target and frames its output with the marker lines. sudo -i joins argv
// into one line for the login shell, so the script stays on one line and
// reads every variable as "${NAME}". Each begin marker follows a newline, so
// it starts a line of its own after login shell text that has none.
//
// The command runs in the background, in a process group of its own (setsid,
// else job control), and keeps the script's stdin through fd 3; a background
// job otherwise reads /dev/null. Job control goes off right after the start,
// since bash prints a "Done" job line into the stderr frame. On TERM the
// script sends TERM to that group, then KILL a second later, so a command
// that ignores TERM or left children behind still stops, and it closes the
// frame before it exits, ahead of the login shell's logout output.
// The script itself is what sudo relays TERM to, since the spawn starts with
// exec; a dash login shell keeps a plain command as its child.
func projectCommandScript(pwsh bool) string {
	run := `"${` + projectCmdShellEnv + `}" `
	if pwsh {
		run += `-NoProfile -ExecutionPolicy Bypass `
	}
	run += `"${` + projectCmdFlagEnv + `}" "${` + projectCmdTextEnv + `}" <&3 3<&- &`
	begin := `printf '\n%s\n' '` + projectCmdBeginMarker + `'`
	end := `printf "\n%s\n" "` + projectCmdEndMarker + `"`
	kill := func(sig string) string {
		return `kill -s ` + sig + ` -- -"${p}" 2>/dev/null || kill -s ` + sig + ` "${p}" 2>/dev/null; `
	}
	return `exec 3<&0; ` + begin + `; ` + begin + ` >&2; ` +
		`if [ -n "${` + projectCmdDirEnv + `}" ]; then cd "${` + projectCmdDirEnv + `}" || { ` + end + `; ` + end + ` >&2; exit 1; }; fi; ` +
		`p=; trap 'if [ -n "${p}" ]; then ` + kill("TERM") + `sleep 1; ` + kill("KILL") + `fi; ` + end + `; ` + end + ` >&2; exit 143' TERM; ` +
		`if command -v setsid >/dev/null 2>&1; then setsid ` + run + ` else set -m 2>/dev/null; ` + run + ` set +m; fi; ` +
		`p=${!}; wait "${p}" 2>/dev/null; s=${?}; ` + end + `; ` + end + ` >&2; exit "${s}"`
}

// buildProjectCommand returns the command cc-connect runs for a project.
// Without run_as_user it is the plain shellExecCommand in c.dir. Under
// run_as_user it runs as the target through sudo -i, after the per-spawn
// sudo check, with only the allowlisted environment plus c.env; its output
// is framed (read it with commandLineWriter or projectCommandOutput) and a
// cancelled context sends TERM, which the script passes on to the command's
// process group. With c.dir empty the command starts in the target's home.
func buildProjectCommand(ctx context.Context, opts SpawnOptions, c projectCommand) (*exec.Cmd, error) {
	if !opts.IsolationMode() {
		cmd := shellExecCommand(ctx, c.shell, c.flag, c.profile, c.command)
		cmd.Dir = c.dir
		return cmd, nil
	}
	if err := VerifyRunAsUserCheap(ctx, ExecSudoRunner{}, opts.RunAsUser); err != nil {
		return nil, fmt.Errorf("run as %q refused: %w", opts.RunAsUser, err)
	}
	command := c.command
	if c.profile != "" {
		command = c.profile + "\n" + command
	}
	env := append([]string{
		projectCmdShellEnv + "=" + c.shell,
		projectCmdFlagEnv + "=" + c.flag,
		projectCmdTextEnv + "=" + command,
		projectCmdDirEnv + "=" + c.dir,
	}, c.env...)
	opts.WorkDir = ""
	opts.EnvAllowlist = append([]string(nil), opts.EnvAllowlist...)
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			opts.EnvAllowlist = append(opts.EnvAllowlist, k)
		}
	}
	base := strings.ToLower(filepath.Base(c.shell))
	pwsh := strings.HasPrefix(base, "powershell") || strings.HasPrefix(base, "pwsh")
	cmd := BuildSpawnCommand(ctx, opts, "exec", "/bin/sh", "-c", projectCommandScript(pwsh))
	cmd.Env = FilterEnvForSpawn(MergeEnv(os.Environ(), env), opts)
	// sudo relays SIGTERM but not SIGKILL. WaitDelay ends Wait when a child
	// still holds an output pipe after sudo is gone.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

// FilterEnvForSpawn strips env down to the merged allowlist when
// opts.IsolationMode() is true. Belt-and-braces with sudo's own
// --preserve-env, but having cc-connect's spawn argv be the single
// source of truth keeps test assertions clean.
func FilterEnvForSpawn(env []string, opts SpawnOptions) []string {
	if !opts.IsolationMode() {
		return env
	}
	allow := opts.mergedAllowlist()
	allowSet := make(map[string]struct{}, len(allow))
	for _, v := range allow {
		allowSet[v] = struct{}{}
	}
	out := make([]string, 0, len(env))
	for _, e := range env {
		eq := strings.IndexByte(e, '=')
		if eq <= 0 {
			continue
		}
		if _, ok := allowSet[e[:eq]]; ok {
			out = append(out, e)
		}
	}
	return out
}

// SudoRunner runs `sudo <args...>` and returns combined output. Tests
// inject a stub; production uses ExecSudoRunner.
type SudoRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

type ExecSudoRunner struct{}

func (ExecSudoRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "sudo", args...).CombinedOutput()
}

// VerifyRunAsUserCheap runs the two cheap preflight checks that must pass
// before every spawn, not just at startup:
//
//  1. `sudo -n -iu <user> -- /usr/bin/true` must succeed — the supervisor still
//     has passwordless sudo to the target user.
//  2. `sudo -n -iu <user> -- sudo -n /usr/bin/true` must FAIL — the target user
//     cannot non-interactively escalate.
//
// Returns nil if both checks behave as expected. Results are cached for
// verifyCacheTTL keyed by runAsUser so rapid-fire messages don't pay the
// ~100ms cost per spawn. A failure evicts the cache immediately so the
// next spawn re-verifies fresh.
//
// The expensive checks (work_dir access, isolation probe) live in the
// preflight and audit packages and only run at startup / via `cc-connect
// doctor user-isolation`.
func VerifyRunAsUserCheap(ctx context.Context, runner SudoRunner, runAsUser string) error {
	if runAsUser == "" {
		return errors.New("VerifyRunAsUserCheap: runAsUser is empty")
	}
	if verifyCacheHit(runAsUser) {
		return nil
	}
	if out, err := runner.Run(ctx, "-n", "-iu", runAsUser, "--", "/usr/bin/true"); err != nil {
		verifyCacheEvict(runAsUser)
		return fmt.Errorf("passwordless sudo to user %q failed (check that your sudoers rule is present and scoped to this user): %w: %s", runAsUser, err, strings.TrimSpace(string(out)))
	}
	out, err := runner.Run(ctx, "-n", "-iu", runAsUser, "--", "sudo", "-n", "/usr/bin/true")
	if err == nil {
		verifyCacheEvict(runAsUser)
		return fmt.Errorf("target user %q can run passwordless sudo; isolation is meaningless. Remove NOPASSWD sudo for this user. Output: %s", runAsUser, strings.TrimSpace(string(out)))
	}
	verifyCacheStore(runAsUser)
	return nil
}

// verifyCacheTTL is short by design. It absorbs a burst of messages
// (one Slack user typing rapidly) while still re-verifying often enough
// that a sudoers edit during a long idle gap is caught on the next spawn.
const verifyCacheTTL = 30 * time.Second

var (
	verifyCacheMu sync.Mutex
	verifyCache   = map[string]time.Time{}
)

func verifyCacheHit(user string) bool {
	verifyCacheMu.Lock()
	defer verifyCacheMu.Unlock()
	expires, ok := verifyCache[user]
	if !ok {
		return false
	}
	if time.Now().After(expires) {
		delete(verifyCache, user)
		return false
	}
	return true
}

func verifyCacheStore(user string) {
	verifyCacheMu.Lock()
	defer verifyCacheMu.Unlock()
	verifyCache[user] = time.Now().Add(verifyCacheTTL)
}

func verifyCacheEvict(user string) {
	verifyCacheMu.Lock()
	defer verifyCacheMu.Unlock()
	delete(verifyCache, user)
}

// ResetVerifyCache clears all cached positive verification results. Used
// by tests and available for any caller that wants to force a re-check
// on the next spawn (e.g. after reloading sudoers).
func ResetVerifyCache() {
	verifyCacheMu.Lock()
	defer verifyCacheMu.Unlock()
	verifyCache = map[string]time.Time{}
}
