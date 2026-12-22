package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// runUpgrade verifies the release binary and skill before replacing either
// local file. A failed download or checksum leaves the current installation
// untouched.
func runUpgrade(out, diagnostic io.Writer) error {
	executable, err := os.Executable()
	if err != nil {
		return errors.New("cannot locate acc executable")
	}
	if filepath.Ext(executable) == "." || executable == "" {
		return errors.New("cannot locate acc executable")
	}
	repo := os.Getenv("ACC_RELEASE_REPO")
	if repo == "" {
		repo = "litmers-dev/acc"
	}
	if strings.ContainsAny(repo, " /?#") || !strings.Contains(repo, "/") {
		return errors.New("invalid ACC_RELEASE_REPO")
	}
	api := strings.TrimRight(os.Getenv("ACC_RELEASE_API"), "/")
	if api == "" {
		api = "https://api.github.com"
	}
	latestURL := api + "/repos/" + repo + "/releases/latest"
	client := &http.Client{Timeout: 30 * time.Second}
	release, err := getRelease(client, latestURL)
	if err != nil {
		return err
	}
	binaryName := "acc-" + runtime.GOOS + "-" + runtime.GOARCH
	assets := make(map[string]string, len(release.Assets))
	for _, asset := range release.Assets {
		if asset.Name != "" && asset.URL != "" {
			assets[asset.Name] = asset.URL
		}
	}
	checksumURL, ok := assets["checksums.txt"]
	if !ok {
		return errors.New("release is missing checksums.txt")
	}
	skillURL, ok := assets["SKILL.md"]
	if !ok {
		return errors.New("release is missing SKILL.md")
	}
	binaryURL, ok := assets[binaryName]
	if !ok {
		return fmt.Errorf("release has no asset for %s", binaryName)
	}
	checksums, err := getBytes(client, checksumURL)
	if err != nil {
		return err
	}
	checksumsByName, err := parseChecksums(checksums)
	if err != nil {
		return err
	}
	binary, err := getBytes(client, binaryURL)
	if err != nil {
		return err
	}
	skill, err := getBytes(client, skillURL)
	if err != nil {
		return err
	}
	if err := verifyChecksum(binaryName, binary, checksumsByName); err != nil {
		return err
	}
	if err := verifyChecksum("SKILL.md", skill, checksumsByName); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	targets, err := installedSkillTargets(home)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		targets, err = agentSkillTargets(home, "codex")
		if err != nil {
			return err
		}
	}
	mode := os.FileMode(0700)
	if info, statErr := os.Stat(executable); statErr == nil {
		mode = info.Mode().Perm()
	}
	if err := replaceFiles(executable, binary, mode, targets, skill); err != nil {
		return err
	}
	fmt.Fprintf(out, "Upgraded acc to %s and updated %d skill file(s).\n", release.TagName, len(targets))
	return nil
}

func getRelease(client *http.Client, endpoint string) (githubRelease, error) {
	b, err := getBytes(client, endpoint)
	if err != nil {
		return githubRelease{}, err
	}
	var release githubRelease
	if err := json.Unmarshal(b, &release); err != nil || release.TagName == "" {
		return githubRelease{}, errors.New("invalid GitHub release response")
	}
	return release, nil
}

func getBytes(client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid release URL")
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "acc-cli")
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("release download failed")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("release download returned HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20+1))
	if err != nil || len(b) > 64<<20 {
		return nil, errors.New("release asset is too large or incomplete")
	}
	return b, nil
}

func parseChecksums(data []byte) (map[string]string, error) {
	result := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		result[name] = strings.ToLower(fields[0])
	}
	if len(result) == 0 {
		return nil, errors.New("invalid checksums.txt")
	}
	return result, nil
}

func verifyChecksum(name string, data []byte, checksums map[string]string) error {
	want, ok := checksums[name]
	if !ok {
		return fmt.Errorf("checksums.txt has no entry for %s", name)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("checksum mismatch for %s", name)
	}
	return nil
}

func installedSkillTargets(home string) ([]string, error) {
	targets, err := agentSkillTargets(home, "all")
	if err != nil {
		return nil, err
	}
	var installed []string
	for _, target := range targets {
		info, err := os.Stat(target)
		if err == nil && info.Mode().IsRegular() {
			installed = append(installed, target)
		} else if err != nil && !os.IsNotExist(err) {
			return nil, errors.New("cannot inspect installed skill")
		}
	}
	return installed, nil
}

func replaceFiles(binaryPath string, binary []byte, binaryMode os.FileMode, skillPaths []string, skill []byte) error {
	if info, err := os.Lstat(binaryPath); err != nil || !info.Mode().IsRegular() {
		return errors.New("acc executable must be a regular file")
	}
	tmp, err := os.CreateTemp(filepath.Dir(binaryPath), ".acc-upgrade-*")
	if err != nil {
		return errors.New("cannot stage executable")
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(binaryMode); err != nil {
		tmp.Close()
		return errors.New("cannot prepare executable")
	}
	if _, err := tmp.Write(binary); err != nil || tmp.Close() != nil {
		return errors.New("cannot stage executable")
	}
	for _, path := range skillPaths {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return errors.New("cannot create skill directory")
		}
		if err := writeSkillAtomically(path, skill); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, binaryPath); err != nil {
		return errors.New("cannot replace executable")
	}
	return nil
}

func writeSkillAtomically(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".SKILL.md-*")
	if err != nil {
		return errors.New("cannot stage skill")
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return errors.New("cannot prepare skill")
	}
	if _, err := tmp.Write(data); err != nil || tmp.Close() != nil {
		return errors.New("cannot stage skill")
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return errors.New("cannot replace skill")
	}
	return nil
}
