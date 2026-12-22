package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestParseAndVerifyChecksums(t *testing.T) {
	binary := []byte("binary")
	skill := []byte("skill")
	binarySum := sha256.Sum256(binary)
	skillSum := sha256.Sum256(skill)
	checksums, err := parseChecksums([]byte(hex.EncodeToString(binarySum[:]) + "  acc-darwin-arm64\n" + hex.EncodeToString(skillSum[:]) + "  SKILL.md\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum("acc-darwin-arm64", binary, checksums); err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum("SKILL.md", skill, checksums); err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum("SKILL.md", []byte("tampered"), checksums); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal("tampered skill was accepted")
	}
}

func TestAgentSkillTargets(t *testing.T) {
	home := "/tmp/acc-home"
	targets, err := agentSkillTargets(home, "all")
	if err != nil || len(targets) != 6 {
		t.Fatalf("unexpected all-agent targets: %v %d", err, len(targets))
	}
	if _, err := agentSkillTargets(home, "unknown"); err == nil {
		t.Fatal("unknown agent accepted")
	}
}
