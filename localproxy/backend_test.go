package localproxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestDiscoveryAndHealth(t *testing.T) {
	for _, tc := range []struct {
		name, os, version         string
		missing, unhealthy, local bool
	}{
		{"mac", "darwin", "ego-browser 0.6.3.14", false, false, true},
		{"windows", "windows", "ego-browser 1.0.0", false, false, true},
		{"old", "darwin", "0.6.2", false, false, false},
		{"invalid version", "darwin", "secret-canary", false, false, false},
		{"missing mac", "darwin", "", true, false, false},
		{"missing windows", "windows", "", true, false, false},
		{"unhealthy", "darwin", "0.6.3.14", false, true, false},
		{"linux", "linux", "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			host := Host{OS: tc.os, Home: "/personal", LookPath: func(name string) (string, error) {
				if name != "ego-browser.exe" {
					t.Fatal(name)
				}
				if tc.missing {
					return "", errors.New("secret-canary")
				}
				return "/windows/ego-browser.exe", nil
			}, Run: func(ctx context.Context, binary string, args ...string) ([]byte, error) {
				calls++
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded probe")
				}
				if tc.os == "darwin" && binary != filepath.Join("/personal", ".local", "bin", "ego-browser") {
					t.Fatal(binary)
				}
				if tc.missing {
					return nil, errors.New("secret-canary")
				}
				if args[0] == "--version" {
					return []byte(tc.version), nil
				}
				if args[0] != "--ego-server-name=acc-session-1" || args[1] != "nodejs" {
					t.Fatal(args)
				}
				if tc.unhealthy {
					return []byte("secret-canary"), errors.New("secret-canary")
				}
				return []byte("ACC_EGO_HEALTH_OK\n"), nil
			}}
			choice, err := Select(context.Background(), "auto", "session-1", host)
			if err != nil || choice.Local != tc.local {
				t.Fatalf("%+v %v", choice, err)
			}
			if !tc.local && choice.Browser != "chromium" {
				t.Fatal(choice)
			}
			if strings.Contains(choice.Guidance, "secret-canary") {
				t.Fatal("leaked process output")
			}
			if tc.os == "linux" && calls != 0 {
				t.Fatal("Linux must not probe/install Ego")
			}
		})
	}
}

func TestDefaultsAndInput(t *testing.T) {
	host := Host{Run: func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("unexpected subprocess")
		return nil, nil
	}}
	choice, err := Select(context.Background(), "chromium", "one", host)
	if err != nil || choice.Browser != "chromium" || choice.Local {
		t.Fatal(choice, err)
	}
	for _, id := range []string{"", "../one", "one\nsecret", "--other", strings.Repeat("x", 65)} {
		if _, err := Namespace(id); err == nil {
			t.Fatal("accepted invalid namespace")
		}
	}
	if _, err := Select(context.Background(), "other", "one", host); err == nil {
		t.Fatal("accepted unknown backend")
	}
}

func TestExplicitImportDoesNotExposeOutput(t *testing.T) {
	for _, browser := range []string{"chrome", "edge", "brave"} {
		var imported []string
		host := Host{OS: "darwin", Home: "/personal", Run: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "--version" {
				return []byte("0.6.3.14"), nil
			}
			if args[0] == "browser" {
				imported = args
				return []byte("cookie-secret-canary"), errors.New("oauth-secret-canary")
			}
			return []byte("ACC_EGO_HEALTH_OK"), nil
		}}
		err := Import(context.Background(), browser, host)
		if err == nil || strings.Contains(err.Error(), "canary") {
			t.Fatal("unsafe import failure")
		}
		if !reflect.DeepEqual(imported, []string{"browser", "import", "--browser", browser}) {
			t.Fatal(imported)
		}
	}
	if err := Import(context.Background(), "chrome", Host{OS: "linux"}); err == nil {
		t.Fatal("Linux import allowed")
	}
	if err := Import(context.Background(), "chrome;echo secret", Host{}); err == nil {
		t.Fatal("invalid import allowed")
	}
}

func TestSubprocessEnvironmentHasNoServiceTokens(t *testing.T) {
	t.Setenv("ACC_TOKEN", "acc-secret-canary")
	t.Setenv("OAUTH_TOKEN", "oauth-secret-canary")
	t.Setenv("ANTHROPIC_API_KEY", "provider-secret-canary")
	t.Setenv("HTTPS_PROXY", "proxy-secret-canary")
	for _, entry := range LocalEnv() {
		if strings.Contains(entry, "secret-canary") {
			t.Fatal("credential inherited")
		}
	}
	if _, ok := os.LookupEnv("ACC_TOKEN"); !ok {
		t.Fatal("test setup failed")
	}
}

func TestExecutableMockDiscoveryAndMissingInstallFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix fixture executed on Linux CI")
	}
	home := t.TempDir()
	binary := filepath.Join(home, ".local", "bin", "ego-browser")
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	host := Host{OS: "darwin", Home: home, Run: Run}
	choice, err := Select(context.Background(), "ego-lite", "one", host)
	if err != nil || choice.Local || choice.Browser != "chromium" || choice.Guidance != InstallGuidance {
		t.Fatal("missing install did not fall back")
	}
	script := "#!/bin/sh\nif [ \"$1\" = '--version' ]; then printf 'ego-browser 0.6.3.14\\n'; exit 0; fi\nif [ \"$1\" = '--ego-server-name=acc-one' ]; then printf 'ACC_EGO_HEALTH_OK\\n'; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	choice, err = Select(context.Background(), "ego-lite", "one", host)
	if err != nil || !choice.Local {
		t.Fatal("healthy executable not selected")
	}
	choice, err = Select(context.Background(), "ego-lite", "two", host)
	if err != nil || choice.Local {
		t.Fatal("wrong namespace did not fail health")
	}
}
