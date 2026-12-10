//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSetupScript runs ../../setup.sh with mocked system tools on PATH so its
// root guard, octal-safe PORT parsing, iptables idempotency, netfilter guard,
// ethtool RX/TX ring raise, and root-only mq check are all exercised directly.
func TestSetupScript(t *testing.T) {
	script, err := filepath.Abs("../../setup.sh")
	if err != nil {
		t.Fatal(err)
	}

	writeMock := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	makeEnv := func(t *testing.T, uid string, qdiscOut string, withNetfilter bool) (string, string, []string) {
		t.Helper()
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		logFile := filepath.Join(tmp, "calls.log")
		rulesFile := filepath.Join(tmp, "iptables.rules")
		sysNet := filepath.Join(tmp, "sysnet")
		for _, d := range []string{
			binDir,
			filepath.Join(sysNet, "eth0", "queues", "tx-0"),
			filepath.Join(sysNet, "eth0", "queues", "tx-1"),
		} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		nfDir := filepath.Join(tmp, "netfilter")
		if withNetfilter {
			if err := os.MkdirAll(nfDir, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		writeMock(binDir, "id", `echo `+uid)
		writeMock(binDir, "sysctl", `echo "sysctl $*" >> "`+logFile+`"`)
		writeMock(binDir, "ip", `echo "default via 10.0.0.1 dev eth0"`)
		writeMock(binDir, "ethtool", `
echo "ethtool $*" >> "`+logFile+`"
if [ "${1:-}" = "-g" ]; then
  cat <<'EOF'
Ring parameters for eth0:
Pre-set maximums:
RX:		4096
RX Mini:	n/a
RX Jumbo:	n/a
TX:		2048
Current hardware settings:
RX:		512
TX:		512
EOF
fi`)
		writeMock(binDir, "tc", `
echo "tc $*" >> "`+logFile+`"
if [ "${1:-}" = "qdisc" ] && [ "${2:-}" = "show" ]; then
  printf '%s\n' '`+qdiscOut+`'
fi`)
		writeMock(binDir, "iptables", `
echo "iptables $*" >> "`+logFile+`"
if [ "${3:-}" = "-C" ]; then
  rule="${*:4}"
  grep -Fxq "$rule" "`+rulesFile+`" 2>/dev/null
  exit $?
fi
if [ "${3:-}" = "-I" ]; then
  # Strip the insert index (arg 5) so -C matches the inserted rule.
  chain="$4"
  shift 5
  echo "$chain $*" >> "`+rulesFile+`"
fi`)

		env := []string{
			"PATH=" + binDir + ":" + os.Getenv("PATH"),
			"NETFILTER_DIR=" + nfDir,
			"SYS_NET_DIR=" + sysNet,
		}
		return logFile, rulesFile, env
	}

	run := func(t *testing.T, env []string) string {
		t.Helper()
		cmd := exec.Command("bash", script)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("setup.sh failed: %v\n%s", err, out)
		}
		return string(out)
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

	t.Run("non_root_exits_untouched", func(t *testing.T) {
		logFile, _, env := makeEnv(t, "1000", "qdisc mq 0: root", true)
		run(t, env)
		if lines := readLines(logFile); len(lines) != 0 {
			t.Fatalf("non-root ran commands: %v", lines)
		}
	})

	t.Run("octal_port_idempotent_and_mq_preserved", func(t *testing.T) {
		qdisc := "qdisc mq 0: root\nqdisc fq_codel 0: parent :1 limit 10240p\nqdisc fq_codel 0: parent :2 limit 10240p"
		logFile, rulesFile, env := makeEnv(t, "0", qdisc, true)
		env = append(env, "PORT=07000")

		run(t, env)
		run(t, env)

		rules := readLines(rulesFile)
		if len(rules) != 2 {
			t.Fatalf("expected 2 iptables rules across 2 runs, got %d: %v", len(rules), rules)
		}
		for _, want := range []string{
			"PREROUTING -p udp --dport 7000:7015 -j CT --notrack",
			"OUTPUT -p udp --sport 7000:7015 -j CT --notrack",
		} {
			if !strings.Contains(strings.Join(rules, "\n"), want) {
				t.Fatalf("missing rule %q in %v", want, rules)
			}
		}

		calls := readLines(logFile)
		inserts := 0
		sawEthtoolG := false
		for _, line := range calls {
			if strings.HasPrefix(line, "iptables -t raw -I ") {
				inserts++
			}
			if strings.Contains(line, "tc qdisc replace") {
				t.Fatalf("root mq with child fq_codel must not trigger tc qdisc replace: %v", calls)
			}
			if line == "ethtool -G eth0 rx 4096 tx 2048" {
				sawEthtoolG = true
			}
			if strings.HasPrefix(line, "ethtool -C ") {
				t.Fatalf("removed ethtool -C still called: %s", line)
			}
		}
		if inserts != 2 {
			t.Fatalf("expected 2 iptables -I calls across 2 runs, got %d", inserts)
		}
		if !sawEthtoolG {
			t.Fatalf("expected ethtool -G eth0 rx 4096 tx 2048 in %v", calls)
		}
	})

	t.Run("missing_netfilter_skips_iptables", func(t *testing.T) {
		logFile, _, env := makeEnv(t, "0", "qdisc mq 0: root", false)
		run(t, env)
		for _, line := range readLines(logFile) {
			if strings.HasPrefix(line, "iptables ") {
				t.Fatalf("iptables called without NETFILTER_DIR: %s", line)
			}
		}
	})

	t.Run("root_fq_codel_replaced_with_mq", func(t *testing.T) {
		logFile, _, env := makeEnv(t, "0", "qdisc fq_codel 0: root refcnt 2 limit 10240p", false)
		run(t, env)
		replaced := false
		for _, line := range readLines(logFile) {
			if line == "tc qdisc replace dev eth0 root mq" {
				replaced = true
			}
		}
		if !replaced {
			t.Fatalf("expected tc qdisc replace dev eth0 root mq in %v", readLines(logFile))
		}
	})
}
