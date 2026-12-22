package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

func sameAPI(a, b string) bool {
	return b != "" && strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func apiHost(raw string) string {
	u, _ := url.Parse(raw)
	return u.Scheme + "://" + u.Host
}

func setupAgent(args []string, in io.Reader, out, diag io.Writer) error {
	login := args[0] == "onboarding"
	args = args[1:]
	if !login {
		if len(args) == 0 || args[0] != "install" {
			return errors.New("usage: acc skills install --agent all|orca|claude|codex|cursor|opencode|gemini [--dry-run]")
		}
		args = args[1:]
	}
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := fs.String("agent", "", "")
	dry := fs.Bool("dry-run", false, "")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return errors.New("invalid setup flags. Run acc --help")
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("need an absolute user home")
	}
	targets, err := agentSkillTargets(home, *agent)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if _, err := fmt.Fprintf(diag, "Skill destination %q\n", target); err != nil {
			return errors.New("cannot display destination")
		}
		if err := installSkill(home, target, true, io.Discard); err != nil {
			return err
		}
	}
	var api string
	if login {
		c, err := loadConfig()
		if err != nil {
			return err
		}
		api = strings.TrimRight(firstNonEmpty(os.Getenv("ACC_API_BASE"), os.Getenv("ACC_API_URL"), c.API, defaultAPIOrigin()), "/")
		if validateOrigin(api) != nil || apiHost(api) != api {
			return errors.New("configure a trusted ACC HTTPS origin")
		}
		fmt.Fprintf(diag, "Authorize usage.read at %s and save the login in the private ACC config.\n", api)
		if c.Token != "" {
			fmt.Fprintln(diag, "This replaces your saved login after approval.")
		}
		if !*dry && os.Getenv("ACC_TOKEN") != "" {
			return errors.New("unset ACC_TOKEN before onboarding to avoid overriding your new login")
		}
	}
	if *dry {
		fmt.Fprintln(out, "Dry run complete. No requests or changes.")
		return nil
	}
	if _, err := fmt.Fprint(diag, "Proceed with setup at this destination? [y/N] "); err != nil {
		return errors.New("cannot display confirmation")
	}
	if in == nil {
		return errors.New("setup cancelled")
	}
	answer, err := bufio.NewReader(io.LimitReader(in, 16)).ReadString('\n')
	if err != nil || !(strings.EqualFold(strings.TrimSpace(answer), "yes") || strings.EqualFold(strings.TrimSpace(answer), "y")) {
		return errors.New("setup cancelled")
	}
	if login {
		token, err := deviceLogin(api, diag)
		if err != nil {
			return err
		}
		if err := saveConfig(authConfig{API: api, Token: token}); err != nil {
			return errors.New("cannot save login. Revoke the grant in ACC Settings and check config permissions")
		}
		fmt.Fprintln(out, "ACC login saved.")
	}
	for _, target := range targets {
		if err := installSkill(home, target, false, out); err != nil {
			if login {
				fmt.Fprintf(diag, "Login saved. Retry with acc skills install --agent %s\n", *agent)
			}
			return err
		}
	}
	return nil
}

// agentSkillTargets returns stable per-agent destinations. "all" installs for
// every supported agent, which makes a release usable without agent-specific
// setup knowledge.
func agentSkillTargets(home, agent string) ([]string, error) {
	dirs := map[string]string{
		"orca":     ".orca",
		"claude":   ".claude",
		"codex":    ".agents",
		"cursor":   ".cursor",
		"opencode": filepath.Join(".config", "opencode"),
		"gemini":   ".gemini",
	}
	if agent == "all" {
		return []string{
			filepath.Join(home, ".orca", "skills", "acc", "SKILL.md"),
			filepath.Join(home, ".claude", "skills", "acc", "SKILL.md"),
			filepath.Join(home, ".agents", "skills", "acc", "SKILL.md"),
			filepath.Join(home, ".cursor", "skills", "acc", "SKILL.md"),
			filepath.Join(home, ".config", "opencode", "skills", "acc", "SKILL.md"),
			filepath.Join(home, ".gemini", "skills", "acc", "SKILL.md"),
		}, nil
	}
	dir, ok := dirs[agent]
	if !ok {
		return nil, errors.New("choose --agent all, orca, claude, codex, cursor, opencode or gemini")
	}
	return []string{filepath.Join(home, dir, "skills", "acc", "SKILL.md")}, nil
}

// Keep file creation rooted under HOME even if an ancestor changes after preflight.
func installSkill(home, target string, check bool, out io.Writer) error {
	data, err := bundledSkill.ReadFile("skill/SKILL.md")
	if err != nil {
		return err
	}
	if !within(target, home) {
		return errors.New("invalid skill destination")
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return errors.New("cannot access home")
	}
	defer root.Close()
	rel, _ := filepath.Rel(home, target)
	dir := "."
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		info, err := root.Lstat(dir)
		if os.IsNotExist(err) {
			if check {
				return nil
			}
			if err := root.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
				return errors.New("cannot create skill directory")
			}
			info, err = root.Lstat(dir)
		}
		if err != nil || !info.IsDir() {
			return errors.New("skill path must contain only real directories")
		}
	}
	info, err := root.Lstat(rel)
	conflict := errors.New("skill destination occupied. Review and move the existing file before retrying")
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
			return conflict
		}
		f, err := root.Open(rel)
		if err != nil {
			return conflict
		}
		defer f.Close()
		old, err := io.ReadAll(io.LimitReader(f, int64(len(data)+1)))
		if err != nil || !bytes.Equal(old, data) {
			return conflict
		}
		fmt.Fprintf(out, "Already installed at %q\n", target)
		return nil
	}
	if !os.IsNotExist(err) {
		return conflict
	}
	if check {
		return nil
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("cannot create skill without overwriting. Check the destination")
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		root.Remove(rel)
		return errors.New("skill write failed")
	}
	fmt.Fprintln(out, target)
	return nil
}
