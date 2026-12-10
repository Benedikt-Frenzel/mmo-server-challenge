//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestSetupScript runs ../../setup.sh with mocked system tools on PATH so its
// root guard, sysctl-only tuning, and best-effort failure path are exercised
// directly.
func TestSetupScript(t *testing.T) {
	script, err := filepath.Abs("../../setup.sh")
	if err != nil {
		t.Fatal(err)
	}

	wantKeys := []string{
		"net.core.rmem_max=33554432",
		"net.core.wmem_max=33554432",
		"net.core.rmem_default=1048576",
		"net.core.wmem_default=1048576",
		"net.core.netdev_max_backlog=250000",
		"net.core.netdev_budget=600",
		"kernel.io_uring_disabled=0",
	}

	writeMock := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	makeEnv := func(t *testing.T, uid string, sysctlExit int) (string, []string) {
		t.Helper()
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		logFile := filepath.Join(tmp, "calls.log")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}

		writeMock(binDir, "id", "echo "+uid)
		writeMock(binDir, "sysctl", `echo "sysctl $*" >> "`+logFile+`"
exit `+strconv.Itoa(sysctlExit))

		// The removed fast path must not come back: any call is a hard failure.
		for _, name := range []string{"iptables", "ethtool", "tc", "ip"} {
			writeMock(binDir, name, `echo "unexpected `+name+` $*" >> "`+logFile+`"
exit 97`)
		}

		return logFile, []string{"PATH=" + binDir + ":" + os.Getenv("PATH")}
	}

	run := func(t *testing.T, env []string) (string, error) {
		t.Helper()
		cmd := exec.Command("bash", script)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	readLines := func(path string) []string {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			return nil
		}
		return strings.Split(s, "\n")
	}

	t.Run("non_root_exits_without_sysctl", func(t *testing.T) {
		logFile, env := makeEnv(t, "1000", 0)
		out, err := run(t, env)
		if err != nil {
			t.Fatalf("non-root setup.sh failed: %v\n%s", err, out)
		}
		if lines := readLines(logFile); len(lines) != 0 {
			t.Fatalf("non-root ran commands: %v", lines)
		}
	})

	t.Run("root_sets_all_sysctls_only", func(t *testing.T) {
		logFile, env := makeEnv(t, "0", 0)
		out, err := run(t, env)
		if err != nil {
			t.Fatalf("setup.sh failed: %v\n%s", err, out)
		}

		lines := readLines(logFile)
		if len(lines) != len(wantKeys) {
			t.Fatalf("expected %d sysctl calls, got %d: %v", len(wantKeys), len(lines), lines)
		}
		called := make(map[string]bool, len(lines))
		for _, line := range lines {
			key, ok := strings.CutPrefix(line, "sysctl -w ")
			if !ok {
				t.Fatalf("setup.sh ran a non-sysctl command: %s", line)
			}
			called[key] = true
		}
		for _, key := range wantKeys {
			if !called[key] {
				t.Errorf("missing sysctl -w %s", key)
			}
		}
	})

	t.Run("sysctl_refusal_still_exits_zero", func(t *testing.T) {
		_, env := makeEnv(t, "0", 1)
		out, err := run(t, env)
		if err != nil {
			t.Fatalf("setup.sh must survive container sysctl refusal: %v\n%s", err, out)
		}
		for _, key := range wantKeys {
			if !strings.Contains(out, "could not set "+key) {
				t.Errorf("missing warning for refused %s in %q", key, out)
			}
		}
	})
}
