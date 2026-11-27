package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"sentra/internal/config"
	"sentra/internal/db"
	"sentra/internal/desktop"
	"sentra/internal/envutil"
	"sentra/internal/logs"
	"sentra/internal/mail"
	"sentra/internal/proxy"
	"sentra/internal/runtime"
	"sentra/internal/shims"
	"sentra/internal/store"
	"sentra/internal/ui"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--exec-shim":
			if len(os.Args) < 3 {
				fmt.Fprintln(os.Stderr, "Usage: sentra --exec-shim <tool> [args...]")
				os.Exit(1)
			}
			if err := runExecShim(os.Args[2], os.Args[3:]); err != nil {
				fmt.Fprintf(os.Stderr, "Sentra shim error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--install-shims":
			if err := runInstallShims(); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--wire-env":
			if len(os.Args) < 3 {
				fmt.Fprintln(os.Stderr, "Usage: sentra --wire-env <project> [sqlite|mariadb]")
				os.Exit(1)
			}
			engine := "sqlite"
			if len(os.Args) >= 4 {
				engine = os.Args[3]
			}
			if err := runWireEnv(os.Args[2], engine); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--version", "-v":
			fmt.Printf("%s v%s\n", config.AppName, config.AppVersion)
			return
		case "--help", "-h":
			printUsage()
			return
		case "--install-desktop":
			if err := desktop.InstallUserDesktop(); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("Sentra installed to ~/.local/bin/sentra and registered in GNOME Application Grid.")
			return
		case "--status":
			if err := runStatus(); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--check-updates":
			if err := runCheckUpdates(); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--uninstall-runtime":
			if len(os.Args) < 3 {
				fmt.Fprintln(os.Stderr, "Usage: sentra --uninstall-runtime <channel>")
				os.Exit(1)
			}
			if err := runUninstallRuntime(os.Args[2]); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		case "--uninstall":
			if err := runFullUninstall(); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		default:
			fmt.Fprintf(os.Stderr, "Unknown option: %s\n\n", os.Args[1])
			printUsage()
			os.Exit(1)
		}
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize configuration: %v\n", err)
		os.Exit(1)
	}

	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open state database: %v\n", err)
		os.Exit(1)
	}

	reg := runtime.NewRegistry()
	sup := runtime.NewSupervisor(cfg, st)
	inst := runtime.NewInstaller(cfg, st, reg, sup)
	scanner := proxy.NewScanner(cfg, st)
	hostsMgr := proxy.NewHostsManager()
	dbSup := db.NewSupervisor(cfg, st)
	valkeySup := db.NewValkeySupervisor(cfg)
	timeMachine := db.NewTimeMachine(cfg, st, dbSup)
	smtpSrv := mail.NewSMTPServer(cfg, st)
	shimsMgr := shims.NewManager(cfg, st)
	logInspector := logs.NewInspector(cfg)

	certMgr, err := proxy.NewCertManager(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize Local Root CA: %v\n", err)
		os.Exit(1)
	}

	webUI := db.NewWebUIManager(cfg, st, dbSup, certMgr, hostsMgr)

	_ = inst.ReconcileOnStartup()
	sup.ReconcileWorkers()
	dbSup.ReconcileMariaDB()
	valkeySup.Reconcile()
	projects, _ := scanner.Scan()
	for _, p := range projects {
		if p.HTTPSEnabled {
			_, _ = certMgr.LoadOrIssueDomainCert(p.Domain)
		}
	}

	proxySrv := proxy.NewServer(cfg, st, certMgr, sup)
	if err := proxySrv.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: reverse proxy failed to start: %v\n", err)
	}

	if err := smtpSrv.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: SMTP catcher failed to start: %v\n", err)
	}

	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = proxySrv.Stop(shutdownCtx)
		_ = smtpSrv.Stop()
		_ = valkeySup.Stop()
		_ = dbSup.StopMariaDB()
		sup.StopAllWorkers()
		_ = st.Close()
	}()

	app := adw.NewApplication(config.AppID, gio.ApplicationFlagsNone)
	app.ConnectActivate(func() {
		win := ui.NewMainWindow(app, cfg, st, inst, sup, scanner, certMgr, hostsMgr, dbSup, valkeySup, timeMachine, webUI, smtpSrv, shimsMgr, logInspector)
		win.Show()
	})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		glib.IdleAdd(func() {
			app.Quit()
		})
	}()

	code := app.Run([]string{os.Args[0]})
	os.Exit(code)
}

func runExecShim(tool string, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err == nil {
		defer func() {
			_ = st.Close()
		}()
	}
	mgr := shims.NewManager(cfg, st)
	return mgr.Execute(tool, args)
}

func runInstallShims() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

	mgr := shims.NewManager(cfg, st)
	dir, err := mgr.Install()
	if err != nil {
		return err
	}
	fmt.Printf("CLI shims installed in %s and registered for fish and bash.\n", dir)
	return nil
}

func runWireEnv(projectName, dbEngine string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

	proj, err := st.GetProjectByName(projectName)
	if err != nil {
		return err
	}
	if proj == nil {
		return fmt.Errorf("project %s not found", projectName)
	}

	envPath, err := envutil.WireProjectEnv(envutil.WireOptions{
		ProjectName: proj.Name,
		ProjectPath: proj.Path,
		Domain:      proj.Domain,
		HTTPSPort:   cfg.HTTPSPort,
		DBEngine:    dbEngine,
		MariaDBPort: cfg.MariaDBPort,
		ValkeyPort:  6379,
		SMTPPort:    cfg.SMTPPort,
	})
	if err != nil {
		return err
	}

	fmt.Printf("Configured %s (%s + Valkey + local HTTPS & SMTP)\n", envPath, dbEngine)
	return nil
}

func runStatus() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

	reg := runtime.NewRegistry()
	sup := runtime.NewSupervisor(cfg, st)
	inst := runtime.NewInstaller(cfg, st, reg, sup)
	dbSup := db.NewSupervisor(cfg, st)
	valkeySup := db.NewValkeySupervisor(cfg)
	_ = inst.ReconcileOnStartup()
	sup.ReconcileWorkers()
	dbSup.ReconcileMariaDB()
	valkeySup.Reconcile()

	certMgr, err := proxy.NewCertManager(cfg)
	if err != nil {
		return err
	}

	runtimes, err := st.ListRuntimes()
	if err != nil {
		return err
	}

	projects, err := st.ListProjects()
	if err != nil {
		return err
	}

	maria, err := st.GetDBService("MariaDB")
	if err != nil {
		return err
	}

	unreadMail, _ := st.UnreadEmailCount()

	fmt.Printf("Sentra v%s\n", config.AppVersion)
	fmt.Printf("Projects Directory : %s (%d registered)\n", cfg.ProjectsDir, len(projects))
	fmt.Printf("Proxy Listeners    : HTTP 127.0.0.1:%d | HTTPS 127.0.0.1:%d\n", cfg.HTTPPort, cfg.HTTPSPort)
	fmt.Printf("Root CA Trust      : %v (%s)\n", certMgr.IsSystemTrusted(), cfg.Paths.RootCACert)
	fmt.Printf("SMTP Catcher       : 127.0.0.1:%d (%d unread)\n", cfg.SMTPPort, unreadMail)

	if maria != nil {
		state := "stopped"
		if maria.IsRunning {
			state = fmt.Sprintf("running (PID %d, %d MB)", maria.PID, maria.MemoryMB)
		}
		fmt.Printf("MariaDB Service    : %s (127.0.0.1:%d)\n", state, maria.Port)
	}

	vkStatus := valkeySup.Status()
	vkState := "stopped"
	if vkStatus.Running {
		vkState = fmt.Sprintf("running (PID %d, %d MB)", vkStatus.PID, vkStatus.MemoryMB)
	}
	fmt.Printf("Valkey Service     : %s (127.0.0.1:%d)\n", vkState, vkStatus.Port)

	fmt.Println("Runtimes:")
	for _, rt := range runtimes {
		status := "not installed"
		if rt.Installed {
			status = fmt.Sprintf("v%s (installed, %d MB)", rt.InstalledVersion, rt.SizeMB)
			if rt.WorkerRunning {
				status += fmt.Sprintf(" [PHP-FPM PID %d]", rt.WorkerPID)
			}
		}
		fmt.Printf("  - %-14s [%s]: %s\n", rt.DisplayName, rt.Channel, status)
	}

	return nil
}

func runCheckUpdates() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

	reg := runtime.NewRegistry()
	sup := runtime.NewSupervisor(cfg, st)
	inst := runtime.NewInstaller(cfg, st, reg, sup)

	fmt.Println("Querying upstream runtime manifests...")
	updates, err := inst.CheckAllUpdates(context.Background())

	runtimes, listErr := st.ListRuntimes()
	if listErr == nil {
		for _, rt := range runtimes {
			fmt.Printf("  - %-14s [%s]: latest v%s\n", rt.DisplayName, rt.Channel, rt.LatestVersion)
		}
	}

	if err != nil {
		return err
	}

	fmt.Printf("Completed. %d update(s) available for installed runtimes.\n", updates)
	return nil
}

func runUninstallRuntime(channel string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	st, err := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

	reg := runtime.NewRegistry()
	sup := runtime.NewSupervisor(cfg, st)
	inst := runtime.NewInstaller(cfg, st, reg, sup)

	if err := inst.Uninstall(channel); err != nil {
		return err
	}

	fmt.Printf("Runtime slot %s uninstalled cleanly.\n", channel)
	return nil
}

func runFullUninstall() error {
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}

	if cfg, cfgErr := config.Load(); cfgErr == nil {
		valkeySup := db.NewValkeySupervisor(cfg)
		_ = valkeySup.Stop()

		if st, stErr := store.Open(cfg.Paths.DBPath, cfg.Paths.SocketsDir); stErr == nil {
			dbSup := db.NewSupervisor(cfg, st)
			_ = dbSup.StopMariaDB()
			sup := runtime.NewSupervisor(cfg, st)
			sup.StopAllWorkers()
			_ = st.Close()
		}
		if certMgr, certErr := proxy.NewCertManager(cfg); certErr == nil {
			_ = certMgr.RemoveSystemTrust()
		}
	}

	hostsMgr := proxy.NewHostsManager()
	_ = hostsMgr.Clean()

	_ = os.RemoveAll(paths.DataDir)
	_ = os.RemoveAll(paths.ConfigDir)

	if homeDir, homeErr := os.UserHomeDir(); homeErr == nil {
		_ = os.Remove(filepath.Join(homeDir, ".local", "share", "applications", "id.sentra.DevSuite.desktop"))
		_ = os.Remove(filepath.Join(homeDir, ".local", "share", "icons", "hicolor", "scalable", "apps", "id.sentra.DevSuite.svg"))
		_ = os.Remove(filepath.Join(homeDir, ".config", "systemd", "user", "sentra.service"))
		_ = os.Remove(filepath.Join(homeDir, ".config", "fish", "conf.d", "sentra.fish"))
	}

	fmt.Println("Sentra has been cleanly uninstalled. Your ~/WebProjects directory was preserved.")
	return nil
}

func printUsage() {
	fmt.Printf(`Sentra v%s - Local Web Development Suite for Fedora Workstation

Usage:
  sentra                               Launch the GNOME desktop interface
  sentra --install-desktop             Install binary to ~/.local/bin and register GNOME app icon
  sentra --install-shims               Generate CLI shims in ~/.local/share/sentra/bin (fish & bash)
  sentra --wire-env <project> [engine] Auto-configure project .env (sqlite or mariadb)
  sentra --status                      Display configured paths, ports, and runtime status
  sentra --check-updates               Query upstream PHP, Composer, and Node.js releases
  sentra --uninstall-runtime <channel> Cleanly remove a specific runtime slot
  sentra --uninstall                   Stop workers, clean system trust & /etc/hosts, remove XDG data
  sentra --version                     Display version information
  sentra --help                        Display this help message
`, config.AppVersion)
}