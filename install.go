package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Installazione come servizio, integrata nell'eseguibile:
//   onoda -install -public-url https://nodo1.example.com:65045 [-token <cluster_token>] [-dir /opt/onoda]

const openrcTpl = `#!/sbin/openrc-run
# generato da onoda -install
name="onoda"
description="onoda - monitoraggio distribuito"
command="{{DIR}}/onoda"
command_args="-dir {{DIR}}"
command_user="root"
supervisor="supervise-daemon"
respawn_delay=5
respawn_max=0

depend() {
	need net
	use dns logger
	after firewall ntpd chronyd
}
`

const systemdTpl = `# generato da onoda -install
[Unit]
Description=onoda - monitoraggio distribuito
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
WorkingDirectory={{DIR}}
ExecStart={{DIR}}/onoda -dir {{DIR}}
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`

const logrotateTpl = `{{DIR}}/logs/onoda.log {
	weekly
	rotate 8
	compress
	missingok
	notifempty
	copytruncate
}
`

func tpl(s, dir string) string { return strings.ReplaceAll(s, "{{DIR}}", dir) }

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst) // sostituzione atomica anche con il servizio in esecuzione
}

func runInstall(dir, publicURL, token string) error {
	if os.Geteuid() != 0 {
		return errors.New("eseguire come root")
	}
	dir, _ = filepath.Abs(dir)
	var initSys string
	switch {
	case fileExists("/sbin/openrc-run"):
		initSys = "openrc"
	case fileExists("/run/systemd/system"):
		initSys = "systemd"
	default:
		return errors.New("né OpenRC né systemd rilevati")
	}
	fmt.Println(">> sistema di init:", initSys)

	if err := setupLayout(dir); err != nil {
		return err
	}

	// eseguibile
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	dst := filepath.Join(dir, "onoda")
	if exe != dst {
		if err := copyFile(exe, dst, 0o755); err != nil {
			return fmt.Errorf("copia eseguibile: %w", err)
		}
		fmt.Println(">> eseguibile copiato in", dst)
	}

	// configurazione locale
	cfgPath := filepath.Join(dir, "onoda.json")
	cfg, _, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	if publicURL != "" {
		cfg.PublicURL = strings.TrimRight(publicURL, "/")
	}
	if token != "" {
		if len(token) < 16 {
			return errors.New("token troppo corto (min 16 caratteri)")
		}
		cfg.ClusterToken = token
	}
	if err := writeConfig(cfgPath, cfg); err != nil {
		return err
	}

	// curl serve allo script di alert Telegram
	if _, err := exec.LookPath("curl"); err != nil {
		fmt.Println(">> installazione di curl (usato da actions/alert.sh)")
		if _, e := exec.LookPath("apk"); e == nil {
			err = run("apk", "add", "--no-cache", "curl")
		} else if _, e := exec.LookPath("apt-get"); e == nil {
			if err = run("apt-get", "update", "-qq"); err == nil {
				err = run("apt-get", "install", "-y", "-qq", "curl")
			}
		}
		if err != nil {
			fmt.Println("!! curl non installato:", err)
		}
	}

	if fileExists("/etc/logrotate.d") {
		_ = os.WriteFile("/etc/logrotate.d/onoda", []byte(tpl(logrotateTpl, dir)), 0o644)
	}

	start := cfg.PublicURL != ""
	switch initSys {
	case "openrc":
		if err := os.WriteFile("/etc/init.d/onoda", []byte(tpl(openrcTpl, dir)), 0o755); err != nil {
			return err
		}
		if err := run("rc-update", "add", "onoda", "default"); err != nil {
			return err
		}
		if start {
			if err := run("rc-service", "onoda", "restart"); err != nil {
				return err
			}
		}
	case "systemd":
		if err := os.WriteFile("/etc/systemd/system/onoda.service", []byte(tpl(systemdTpl, dir)), 0o644); err != nil {
			return err
		}
		if err := run("systemctl", "daemon-reload"); err != nil {
			return err
		}
		if err := run("systemctl", "enable", "onoda"); err != nil {
			return err
		}
		if start {
			if err := run("systemctl", "restart", "onoda"); err != nil {
				return err
			}
		}
	}

	if !start {
		fmt.Println(">> servizio installato e abilitato al boot, NON avviato: manca public_url.")
		fmt.Println("   rilanciare con: onoda -install -public-url https://<host>:65045 [-token <cluster_token>]")
		return nil
	}
	fmt.Println(">> servizio onoda installato, abilitato al boot e avviato")
	fmt.Println(">> configurazione:", cfgPath, "- cluster_token:", cfg.ClusterToken)
	fmt.Println("   (usare lo stesso token sugli altri nodi: -token", cfg.ClusterToken+")")
	fmt.Println(">> credenziali web UI:", filepath.Join(dir, "ui-credentials.txt"), "(create al primo avvio del servizio)")
	fmt.Println(">> web UI: http://127.0.0.1:65046 (solo locale: ssh -L 65046:127.0.0.1:65046 <nodo>)")
	return nil
}
