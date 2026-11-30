//go:build !windows

package core

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestSkillRegistryListAll_RunAsUserReadsOnlyUnlinkedSkillFiles(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "config.toml")
	if err := os.WriteFile(secret, []byte("token = \"secret\""), 0o600); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(outside, "store.json")
	if err := os.WriteFile(store, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSkillFile(t, filepath.Join(root, "plain", "SKILL.md"), "Plain skill")
	writeSkillFile(t, filepath.Join(outside, "linked-folder", "SKILL.md"), "Skill in a linked folder")
	if err := os.Symlink(filepath.Join(outside, "linked-folder"), filepath.Join(root, "linked-folder")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "symlinked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "symlinked", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "hardlinked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(store, filepath.Join(root, "hardlinked", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "fifo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "fifo", "SKILL.md"), 0o644); err != nil {
		t.Fatal(err)
	}

	e := newTestEngine()
	e.skills.SetDirs([]string{root})
	e.SetRunAs("agent", nil)

	var got []string
	for _, s := range e.ListSkills() {
		got = append(got, s.Name)
	}
	slices.Sort(got)
	if want := []string{"linked-folder", "plain"}; !slices.Equal(got, want) {
		t.Fatalf("run_as_user skills = %q, want %q", got, want)
	}

	if err := os.Remove(filepath.Join(root, "fifo", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	e.SetRunAs("", nil)
	if s := e.skills.Resolve("symlinked"); s == nil || s.Prompt != "token = \"secret\"" {
		t.Fatalf("without run_as_user the symlinked SKILL.md = %+v, want it read", s)
	}
}

func TestSkillRegistryListAll_RunAsUserSkipsASkillFileNotOwnedByItsFolderOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving a file another owner needs root")
	}
	root := t.TempDir()
	writeSkillFile(t, filepath.Join(root, "own", "SKILL.md"), "Own skill")
	writeSkillFile(t, filepath.Join(root, "foreign", "SKILL.md"), "Foreign skill")
	if err := os.Chown(filepath.Join(root, "foreign", "SKILL.md"), 1, -1); err != nil {
		t.Fatal(err)
	}

	r := NewSkillRegistry()
	r.SetDirs([]string{root})
	r.SetSkipLinked(true)
	if r.Resolve("own") == nil || r.Resolve("foreign") != nil {
		t.Fatalf("own = %v, foreign = %v; want only own read", r.Resolve("own"), r.Resolve("foreign"))
	}
}

func TestCommandRegistry_RunAsUserReadsOnlyUnlinkedCommandFiles(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "config.toml")
	if err := os.WriteFile(secret, []byte("token = \"secret\""), 0o600); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(outside, "store.json")
	if err := os.WriteFile(store, []byte("{\"history\": \"private\"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plain.md"), []byte("Plain prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "symlinked.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(store, filepath.Join(dir, "hardlinked.md")); err != nil {
		t.Fatal(err)
	}

	e := newTestEngine()
	e.commands.SetAgentDirs([]string{dir})
	e.SetRunAs("agent", nil)

	if c, ok := e.commands.Resolve("plain"); !ok || c.Prompt != "Plain prompt" {
		t.Fatalf("plain = %+v, %v; want it read", c, ok)
	}
	for _, name := range []string{"symlinked", "hardlinked"} {
		if c, ok := e.commands.Resolve(name); ok {
			t.Errorf("%s resolved to %q under run_as_user", name, c.Prompt)
		}
	}
	for _, c := range e.commands.ListAll() {
		if (c.Name == "symlinked" || c.Name == "hardlinked") && c.Description != "" {
			t.Errorf("%s listed with description %q under run_as_user", c.Name, c.Description)
		}
	}

	e.SetRunAs("", nil)
	if c, ok := e.commands.Resolve("symlinked"); !ok || c.Prompt != "token = \"secret\"" {
		t.Fatalf("without run_as_user symlinked = %+v, %v; want it read", c, ok)
	}
}

func TestReadHeartbeatMD_RunAsUserSkipsLinkedFiles(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "config.toml")
	if err := os.WriteFile(secret, []byte("token = \"secret\""), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]func(string, string) error{"symlinked": os.Symlink, "hardlinked": os.Link} {
		dir := t.TempDir()
		if err := link(secret, filepath.Join(dir, "HEARTBEAT.md")); err != nil {
			t.Fatal(err)
		}
		if got := readHeartbeatMD(dir, true); got != "" {
			t.Errorf("%s HEARTBEAT.md under run_as_user = %q, want it skipped", name, got)
		}
		if got := readHeartbeatMD(dir, false); got != "token = \"secret\"" {
			t.Errorf("%s HEARTBEAT.md without run_as_user = %q, want it read", name, got)
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "HEARTBEAT.md"), []byte("- check inbox"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readHeartbeatMD(dir, true); got != "- check inbox" {
		t.Errorf("plain HEARTBEAT.md under run_as_user = %q, want it read", got)
	}
}

func TestCmdMemory_RunAsUserDoesNotShowALinkedProjectFile(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(secret, []byte("token = \"secret\""), 0o600); err != nil {
		t.Fatal(err)
	}
	projectFile := filepath.Join(t.TempDir(), "CLAUDE.md")
	if err := os.Symlink(secret, projectFile); err != nil {
		t.Fatal(err)
	}

	show := func(runAs string) []string {
		p := &stubPlatformEngine{n: "test"}
		e := NewEngine("test", &stubMemoryAgentFull{projectFile: projectFile}, []Platform{p}, "", LangEnglish)
		e.SetRunAs(runAs, nil)
		msg := &Message{SessionKey: "test:ch:user1", Content: "/memory", ReplyCtx: "ctx"}
		e.handleCommand(p, msg, msg.Content)
		return p.getSent()
	}
	for _, s := range show("agent") {
		if strings.Contains(s, "secret") {
			t.Fatalf("run_as_user /memory showed the symlink target: %q", s)
		}
	}
	if sent := show(""); !slices.ContainsFunc(sent, func(s string) bool { return strings.Contains(s, "secret") }) {
		t.Fatalf("without run_as_user /memory = %q, want the file shown", sent)
	}
}
