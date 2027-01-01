package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func runScript(t *testing.T, script string, env []string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
	cmd.Env = env
	return cmd.CombinedOutput()
}

func TestApplyConfigScript(t *testing.T) {
	script := filepath.Join("..", "..", "deploy", "newsagent-apply-config")

	t.Run("valid candidate replaces live and keeps a backup", func(t *testing.T) {
		dir := t.TempDir()
		live := filepath.Join(dir, "etc", "newsagent", "config.json")
		if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(live), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(live, []byte("old"), 0o640); err != nil {
			t.Fatal(err)
		}
		candidate := filepath.Join(dir, "candidate.json")
		if err := os.WriteFile(candidate, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		secrets := filepath.Join(dir, "secrets.env")
		if err := os.WriteFile(secrets, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		binDir := filepath.Join(dir, "bin")
		if err := os.Mkdir(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		logPath := filepath.Join(dir, "args")
		writeScript(t, binDir, "systemd-run", `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_SYSTEMD_RUN_LOG"
exit 0
`)
		env := append(os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"NEWSAGENT_CONFIG="+live,
			"NEWSAGENT_SECRETS="+secrets,
			"NEWSAGENT_BIN=/usr/local/bin/newsagent",
			"FAKE_SYSTEMD_RUN_LOG="+logPath,
		)
		if out, err := runScript(t, script, env, candidate); err != nil {
			t.Fatalf("apply failed: %v\n%s", err, out)
		}
		if got, _ := os.ReadFile(live); string(got) != "new" {
			t.Fatalf("live config = %q, want new", got)
		}
		info, err := os.Stat(live)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 { // as before
			t.Fatalf("live mode = %v, want 0640", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(filepath.Dir(live))
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("existing config dir mode = %v, want 0700", dirInfo.Mode().Perm())
		}
		backups, _ := filepath.Glob(live + ".bak-*")
		if len(backups) != 1 {
			t.Fatalf("backups = %v, want 1", backups)
		}
		if got, _ := os.ReadFile(backups[0]); string(got) != "old" {
			t.Fatalf("backup = %q, want old", got)
		}
		logged, _ := os.ReadFile(logPath)
		for _, want := range []string{"EnvironmentFile=" + secrets, "/usr/local/bin/newsagent", "-config", "check"} {
			if !strings.Contains(string(logged), want) {
				t.Errorf("systemd-run args lack %q:\n%s", want, logged)
			}
		}
	})

	t.Run("first config is readable by root only", func(t *testing.T) {
		dir := t.TempDir()
		live := filepath.Join(dir, "config.json")
		candidate := filepath.Join(dir, "candidate.json")
		if err := os.WriteFile(candidate, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeScript(t, dir, "systemd-run", "#!/bin/sh\n")
		env := append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "NEWSAGENT_CONFIG="+live)
		if out, err := runScript(t, script, env, candidate); err != nil {
			t.Fatalf("apply failed: %v\n%s", err, out)
		}
		if info, err := os.Stat(live); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("live config: %v %v, want mode 0600", info, err)
		}
	})

	t.Run("symlinked config keeps its target's mode", func(t *testing.T) {
		dir := t.TempDir()
		target, live := filepath.Join(dir, "target.json"), filepath.Join(dir, "config.json")
		candidate := filepath.Join(dir, "candidate.json")
		for path, mode := range map[string]os.FileMode{target: 0o600, candidate: 0o644} {
			if err := os.WriteFile(path, []byte("x"), mode); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(target, live); err != nil {
			t.Fatal(err)
		}
		writeScript(t, dir, "systemd-run", "#!/bin/sh\n")
		env := append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "NEWSAGENT_CONFIG="+live)
		if out, err := runScript(t, script, env, candidate); err != nil {
			t.Fatalf("apply failed: %v\n%s", err, out)
		}
		if info, err := os.Stat(live); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("live config: %v %v, want mode 0600", info, err)
		}
	})

	t.Run("invalid candidate leaves live untouched", func(t *testing.T) {
		dir := t.TempDir()
		live := filepath.Join(dir, "config.json")
		if err := os.WriteFile(live, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		candidate := filepath.Join(dir, "candidate.json")
		if err := os.WriteFile(candidate, []byte("bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		secrets := filepath.Join(dir, "secrets.env")
		if err := os.WriteFile(secrets, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		binDir := filepath.Join(dir, "bin")
		if err := os.Mkdir(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeScript(t, binDir, "systemd-run", `#!/bin/sh
exit 1
`)
		env := append(os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"NEWSAGENT_CONFIG="+live,
			"NEWSAGENT_SECRETS="+secrets,
			"NEWSAGENT_BIN=/usr/local/bin/newsagent",
		)
		if out, err := runScript(t, script, env, candidate); err == nil {
			t.Fatalf("apply succeeded for invalid candidate:\n%s", out)
		}
		if got, _ := os.ReadFile(live); string(got) != "old" {
			t.Fatalf("live config changed to %q", got)
		}
		if leftovers, _ := filepath.Glob(live + ".*"); len(leftovers) != 0 {
			t.Fatalf("leftover files after failed apply: %v", leftovers)
		}
	})

	t.Run("terminated validation cleans up temp copy", func(t *testing.T) {
		dir := t.TempDir()
		live := filepath.Join(dir, "etc", "newsagent", "config.json")
		if err := os.MkdirAll(filepath.Dir(live), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(live, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		candidate := filepath.Join(dir, "candidate.json")
		if err := os.WriteFile(candidate, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		secrets := filepath.Join(dir, "secrets.env")
		if err := os.WriteFile(secrets, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		binDir := filepath.Join(dir, "bin")
		if err := os.Mkdir(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeScript(t, binDir, "systemd-run", `#!/bin/sh
kill -TERM "$PPID"
exit 1
`)
		env := append(os.Environ(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
			"NEWSAGENT_CONFIG="+live,
			"NEWSAGENT_SECRETS="+secrets,
			"NEWSAGENT_BIN=/usr/local/bin/newsagent",
		)
		if out, err := runScript(t, script, env, candidate); err == nil {
			t.Fatalf("apply succeeded after SIGTERM:\n%s", out)
		}
		if got, _ := os.ReadFile(live); string(got) != "old" {
			t.Fatalf("live config changed to %q", got)
		}
		if leftovers, _ := filepath.Glob(live + ".*"); len(leftovers) != 0 {
			t.Fatalf("leftover files after SIGTERM: %v", leftovers)
		}
	})
}

func TestNotifyFailureScript(t *testing.T) {
	script := filepath.Join("..", "..", "deploy", "newsagent-notify-failure")
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	// Deliberately invalid JSON: the alert must still find chat_id when a config
	// edit broke the config.
	if err := os.WriteFile(config, []byte(`{"telegram": {"chat_id": "123",`), 0o644); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "secrets.env")
	if err := os.WriteFile(secrets, []byte("TELEGRAM_BOT_TOKEN=secret-token\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	argsPath := filepath.Join(dir, "curl-args")
	stdinPath := filepath.Join(dir, "curl-stdin")
	writeScript(t, binDir, "curl", `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_CURL_ARGS"
cat > "$FAKE_CURL_STDIN"
exit "${FAKE_CURL_EXIT:-0}"
`)
	writeScript(t, binDir, "systemctl", `#!/bin/sh
echo exit-code
`)
	state := filepath.Join(dir, "state")
	baseEnv := append(os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"NEWSAGENT_CONFIG="+config,
		"NEWSAGENT_SECRETS="+secrets,
		"NEWSAGENT_ALERT_STATE_DIR="+state,
		"FAKE_CURL_ARGS="+argsPath,
		"FAKE_CURL_STDIN="+stdinPath,
	)
	if out, err := runScript(t, script, baseEnv, "newsagent-poll.service"); err != nil {
		t.Fatalf("notify failed: %v\n%s", err, out)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "chat_id=123") || !strings.Contains(string(args), "newsagent-poll.service") {
		t.Fatalf("curl args missing chat/unit:\n%s", args)
	}
	if strings.Contains(string(args), "secret-token") {
		t.Fatalf("token leaked into curl args:\n%s", args)
	}
	stdin, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stdin), `url = "https://api.telegram.org/botsecret-token/sendMessage"`) {
		t.Fatalf("curl stdin lacks token URL:\n%s", stdin)
	}

	// Repeat immediately: throttled, no curl call.
	if err := os.Remove(argsPath); err != nil {
		t.Fatal(err)
	}
	if out, err := runScript(t, script, baseEnv, "newsagent-poll.service"); err != nil {
		t.Fatalf("throttled notify failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(argsPath); !os.IsNotExist(err) {
		t.Fatalf("throttled notify called curl (err=%v)", err)
	}

	// Zero interval sends again.
	env2 := append(append([]string{}, baseEnv...), "NEWSAGENT_ALERT_INTERVAL=0")
	if out, err := runScript(t, script, env2, "newsagent-poll.service"); err != nil {
		t.Fatalf("unthrottled notify failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(argsPath); err != nil {
		t.Fatalf("zero interval did not call curl: %v", err)
	}

	// A failed send does not record the throttle stamp, so the next trigger retries.
	state2 := filepath.Join(dir, "state2")
	envFail := append(append([]string{}, baseEnv...), "NEWSAGENT_ALERT_STATE_DIR="+state2, "FAKE_CURL_EXIT=1")
	if out, err := runScript(t, script, envFail, "newsagent-digest.service"); err == nil {
		t.Fatalf("failed curl reported success:\n%s", out)
	}
	if entries, _ := os.ReadDir(state2); len(entries) != 0 {
		t.Fatalf("failed send left state files: %v", entries)
	}
}

func TestNewsagentUnitsAlertOnFailure(t *testing.T) {
	services, err := filepath.Glob(filepath.Join("..", "..", "deploy", "newsagent-*.service"))
	if err != nil {
		t.Fatal(err)
	}
	if len(services) < 6 {
		t.Fatalf("found only %d service units", len(services))
	}
	for _, path := range services {
		if strings.Contains(filepath.Base(path), "@") {
			continue // the alert template itself
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "OnFailure=newsagent-alert@%n.service") {
			t.Errorf("%s lacks OnFailure=newsagent-alert@%%n.service", filepath.Base(path))
		}
	}
}

// The config is root-only, so every service must get it from systemd.
func TestServicesLoadConfigCredential(t *testing.T) {
	units, err := filepath.Glob(filepath.Join("..", "..", "deploy", "newsagent-*.service"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, unit := range units {
		if strings.Contains(unit, "@") {
			continue // the alert runs as root
		}
		n++
		b, err := os.ReadFile(unit)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"\nLoadCredential=config.json:/etc/newsagent/config.json\n",
			"\nExecStart=/usr/local/bin/newsagent -config ${CREDENTIALS_DIRECTORY}/config.json "} {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s lacks %q", unit, want)
			}
		}
	}
	if n != 6 {
		t.Errorf("%d services, want 6", n)
	}
}
