package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sentra/internal/config"
	"sentra/internal/db"
	"sentra/internal/envutil"
	"sentra/internal/proxy"
	"sentra/internal/runtime"
	"sentra/internal/shims"
	"sentra/internal/store"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// SettingsView exposes workspace settings, CLI shims, .env auto-wiring, Root CA trust, /etc/hosts sync, and uninstallation.
type SettingsView struct {
	root        *adw.ToolbarView
	contentBox  *gtk.Box
	cfg         *config.Config
	store       *store.Store
	certs       *proxy.CertManager
	hosts       *proxy.HostsManager
	supervisor  *runtime.Supervisor
	valkeySup   *db.ValkeySupervisor
	shimsMgr    *shims.Manager
	notifyToast func(string)
	onQuitApp   func()
}

// NewSettingsView initializes the interactive Settings screen.
func NewSettingsView(
	cfg *config.Config,
	st *store.Store,
	certs *proxy.CertManager,
	hosts *proxy.HostsManager,
	sup *runtime.Supervisor,
	valkeySup *db.ValkeySupervisor,
	shimsMgr *shims.Manager,
	notify func(string),
	onQuit func(),
) *SettingsView {
	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()
	toolbar.AddTopBar(header)

	scroll := gtk.NewScrolledWindow()
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetVExpand(true)

	contentBox := gtk.NewBox(gtk.OrientationVertical, 0)
	contentBox.SetVExpand(true)
	contentBox.SetHExpand(true)
	scroll.SetChild(contentBox)
	toolbar.SetContent(scroll)

	sv := &SettingsView{
		root:        toolbar,
		contentBox:  contentBox,
		cfg:         cfg,
		store:       st,
		certs:       certs,
		hosts:       hosts,
		supervisor:  sup,
		valkeySup:   valkeySup,
		shimsMgr:    shimsMgr,
		notifyToast: notify,
		onQuitApp:   onQuit,
	}

	sv.Refresh()
	return sv
}

// Widget returns the root widget for embedding in the main stack.
func (sv *SettingsView) Widget() gtk.Widgetter {
	return sv.root
}

// Refresh rebuilds all preference groups on the Settings screen.
func (sv *SettingsView) Refresh() {
	for child := sv.contentBox.FirstChild(); child != nil; child = sv.contentBox.FirstChild() {
		sv.contentBox.Remove(child)
	}

	prefPage := adw.NewPreferencesPage()

	// 1. Terminal CLI Shims & One-Click .env Auto-Wiring
	devToolsGroup := adw.NewPreferencesGroup()
	devToolsGroup.SetTitle("Terminal CLI Shims &amp; Project .env Wiring")
	devToolsGroup.SetDescription("Expose Sentra's PHP, Composer, and Node.js runtimes in fish/bash and auto-configure project .env files.")

	shimRow := adw.NewActionRow()
	shimRow.SetTitle("Terminal Runtime Shims (fish &amp; bash)")
	shimDir := filepath.Join(sv.cfg.Paths.DataDir, "bin")
	if sv.shimsMgr != nil {
		shimDir = sv.shimsMgr.BinDir()
	}
	shimRow.SetSubtitle(shimDir)

	shimInstalled := sv.shimsMgr != nil && sv.shimsMgr.IsInstalled()
	shimPill := gtk.NewLabel("Not Installed")
	shimPill.AddCSSClass("status-pill")
	if shimInstalled {
		shimPill.SetText("Installed")
		shimPill.AddCSSClass("status-pill-active")
	} else {
		shimPill.AddCSSClass("status-pill-idle")
	}
	shimPill.SetVAlign(gtk.AlignCenter)
	shimRow.AddSuffix(shimPill)

	shimBtnLabel := "Install Shims"
	if shimInstalled {
		shimBtnLabel = "Reinstall Shims"
	}
	shimBtn := gtk.NewButtonWithLabel(shimBtnLabel)
	shimBtn.SetVAlign(gtk.AlignCenter)
	shimBtn.ConnectClicked(func() {
		if sv.shimsMgr == nil {
			return
		}
		dir, err := sv.shimsMgr.Install()
		sv.Refresh()
		if err != nil {
			sv.notifyToast(fmt.Sprintf("Failed to install shims: %v", err))
			return
		}
		sv.notifyToast(fmt.Sprintf("CLI shims ready in %s (open a new terminal tab to use)", dir))
	})
	shimRow.AddSuffix(shimBtn)
	devToolsGroup.Add(shimRow)

	envRow := adw.NewActionRow()
	envRow.SetTitle("One-Click Project .env Auto-Wiring")
	envRow.SetSubtitle("Writes APP_URL, DB_*, REDIS_* (127.0.0.1:6379), and MAIL_* (127.0.0.1:1025) into .env")

	rawProjects, _ := sv.store.ListProjects()
	var projects []store.Project
	for _, p := range rawProjects {
		if p.Name != "sentra-db" {
			projects = append(projects, p)
		}
	}

	projectLabels := make([]string, 0, len(projects))
	for _, p := range projects {
		projectLabels = append(projectLabels, p.Name)
	}
	if len(projectLabels) == 0 {
		projectLabels = []string{"No projects"}
	}

	projDrop := gtk.NewDropDownFromStrings(projectLabels)
	projDrop.SetSelected(0)
	projDrop.SetVAlign(gtk.AlignCenter)
	projDrop.SetSensitive(len(projects) > 0)
	envRow.AddSuffix(projDrop)

	engineDrop := gtk.NewDropDownFromStrings([]string{"SQLite", "MariaDB"})
	engineDrop.SetSelected(0)
	engineDrop.SetVAlign(gtk.AlignCenter)
	engineDrop.SetSensitive(len(projects) > 0)
	envRow.AddSuffix(engineDrop)

	wireBtn := gtk.NewButtonWithLabel("Wire .env")
	wireBtn.AddCSSClass("suggested-action")
	wireBtn.SetVAlign(gtk.AlignCenter)
	wireBtn.SetSensitive(len(projects) > 0)
	wireBtn.ConnectClicked(func() {
		if len(projects) == 0 {
			return
		}
		selectedProj := projects[projDrop.Selected()]
		selectedEngine := "sqlite"
		if engineDrop.Selected() == 1 {
			selectedEngine = "mariadb"
		}

		valkeyPort := 6379
		if sv.valkeySup != nil {
			valkeyPort = sv.valkeySup.Port()
		}

		envPath, err := envutil.WireProjectEnv(envutil.WireOptions{
			ProjectName: selectedProj.Name,
			ProjectPath: selectedProj.Path,
			Domain:      selectedProj.Domain,
			HTTPSPort:   sv.cfg.HTTPSPort,
			DBEngine:    selectedEngine,
			MariaDBPort: sv.cfg.MariaDBPort,
			ValkeyPort:  valkeyPort,
			SMTPPort:    sv.cfg.SMTPPort,
		})
		if err != nil {
			sv.notifyToast(fmt.Sprintf("Failed to wire .env: %v", err))
			return
		}
		sv.notifyToast(fmt.Sprintf("Configured %s (%s + Valkey + SMTP)", envPath, strings.ToUpper(selectedEngine)))
	})
	envRow.AddSuffix(wireBtn)
	devToolsGroup.Add(envRow)

	prefPage.Add(devToolsGroup)

	// 2. Local HTTPS & Root CA Trust
	tlsGroup := adw.NewPreferencesGroup()
	tlsGroup.SetTitle("Auto-HTTPS &amp; Local Root CA")
	tlsGroup.SetDescription("Trusted local TLS certificates for *.test domains via Fedora system trust anchors.")

	caRow := adw.NewActionRow()
	caRow.SetTitle("Sentra Local Root CA")
	caRow.SetSubtitle(sv.cfg.Paths.RootCACert)

	isTrusted := sv.certs != nil && sv.certs.IsSystemTrusted()
	trustPill := gtk.NewLabel("Not Trusted")
	trustPill.AddCSSClass("status-pill")
	if isTrusted {
		trustPill.SetText("System Trusted")
		trustPill.AddCSSClass("status-pill-active")
	} else {
		trustPill.AddCSSClass("status-pill-warning")
	}
	trustPill.SetVAlign(gtk.AlignCenter)
	caRow.AddSuffix(trustPill)

	if !isTrusted {
		trustBtn := gtk.NewButtonWithLabel("Trust Root CA")
		trustBtn.AddCSSClass("suggested-action")
		trustBtn.SetVAlign(gtk.AlignCenter)
		trustBtn.ConnectClicked(func() {
			sv.runTrustCA(true)
		})
		caRow.AddSuffix(trustBtn)
	} else {
		untrustBtn := gtk.NewButtonWithLabel("Remove Trust")
		untrustBtn.SetVAlign(gtk.AlignCenter)
		untrustBtn.ConnectClicked(func() {
			sv.runTrustCA(false)
		})
		caRow.AddSuffix(untrustBtn)
	}
	tlsGroup.Add(caRow)
	prefPage.Add(tlsGroup)

	// 3. /etc/hosts Synchronization
	hostsGroup := adw.NewPreferencesGroup()
	hostsGroup.SetTitle("Domain Resolution (/etc/hosts)")
	hostsGroup.SetDescription("Maintains a dedicated Sentra block in /etc/hosts without altering existing entries.")

	autoSyncRow := adw.NewActionRow()
	autoSyncRow.SetTitle("Automatic /etc/hosts Synchronization")
	autoSyncRow.SetSubtitle("Prompt via polkit when new project domains are discovered")

	autoSyncSwitch := gtk.NewSwitch()
	autoSyncSwitch.SetActive(sv.cfg.AutoSyncHosts)
	autoSyncSwitch.SetVAlign(gtk.AlignCenter)
	autoSyncSwitch.ConnectStateSet(func(state bool) bool {
		sv.cfg.AutoSyncHosts = state
		_ = sv.cfg.Save()
		return false
	})
	autoSyncRow.AddSuffix(autoSyncSwitch)
	hostsGroup.Add(autoSyncRow)

	syncNowRow := adw.NewActionRow()
	syncNowRow.SetTitle("Synchronize Project Domains Now")
	syncNowRow.SetSubtitle("Writes active 127.0.0.1 &lt;project&gt;.test entries to /etc/hosts")

	syncBtn := gtk.NewButtonWithLabel("Sync /etc/hosts")
	syncBtn.SetVAlign(gtk.AlignCenter)
	syncBtn.ConnectClicked(func() {
		sv.runSyncHosts()
	})
	syncNowRow.AddSuffix(syncBtn)
	hostsGroup.Add(syncNowRow)
	prefPage.Add(hostsGroup)

	// 4. Workspace & Ports
	generalGroup := adw.NewPreferencesGroup()
	generalGroup.SetTitle("Workspace &amp; Network Ports")

	dirRow := adw.NewActionRow()
	dirRow.SetTitle("Projects Directory")
	dirEntry := gtk.NewEntry()
	dirEntry.SetText(sv.cfg.ProjectsDir)
	dirEntry.SetWidthChars(26)
	dirEntry.SetVAlign(gtk.AlignCenter)
	dirRow.AddSuffix(dirEntry)
	generalGroup.Add(dirRow)

	tldRow := adw.NewActionRow()
	tldRow.SetTitle("Local Top-Level Domain")
	tldEntry := gtk.NewEntry()
	tldEntry.SetText(sv.cfg.TLD)
	tldEntry.SetWidthChars(10)
	tldEntry.SetVAlign(gtk.AlignCenter)
	tldRow.AddSuffix(tldEntry)
	generalGroup.Add(tldRow)

	httpPortRow := adw.NewActionRow()
	httpPortRow.SetTitle("HTTP Reverse Proxy Port")
	httpSpin := gtk.NewSpinButtonWithRange(80, 65535, 1)
	httpSpin.SetValue(float64(sv.cfg.HTTPPort))
	httpSpin.SetVAlign(gtk.AlignCenter)
	httpPortRow.AddSuffix(httpSpin)
	generalGroup.Add(httpPortRow)

	httpsPortRow := adw.NewActionRow()
	httpsPortRow.SetTitle("HTTPS Reverse Proxy Port")
	httpsSpin := gtk.NewSpinButtonWithRange(443, 65535, 1)
	httpsSpin.SetValue(float64(sv.cfg.HTTPSPort))
	httpsSpin.SetVAlign(gtk.AlignCenter)
	httpsPortRow.AddSuffix(httpsSpin)
	generalGroup.Add(httpsPortRow)

	phpSleepRow := adw.NewActionRow()
	phpSleepRow.SetTitle("PHP-FPM Idle Sleep Timeout (minutes)")
	phpSleepSpin := gtk.NewSpinButtonWithRange(1, 240, 1)
	phpSleepSpin.SetValue(float64(sv.cfg.IdleSleepMinutes))
	phpSleepSpin.SetVAlign(gtk.AlignCenter)
	phpSleepRow.AddSuffix(phpSleepSpin)
	generalGroup.Add(phpSleepRow)

	dbSleepRow := adw.NewActionRow()
	dbSleepRow.SetTitle("MariaDB Idle Sleep Timeout (minutes)")
	dbSleepSpin := gtk.NewSpinButtonWithRange(1, 480, 1)
	dbSleepSpin.SetValue(float64(sv.cfg.DBSleepMinutes))
	dbSleepSpin.SetVAlign(gtk.AlignCenter)
	dbSleepRow.AddSuffix(dbSleepSpin)
	generalGroup.Add(dbSleepRow)

	saveRow := adw.NewActionRow()
	saveRow.SetTitle("Apply Configuration")
	saveRow.SetSubtitle("Port changes take effect on next application restart")
	saveBtn := gtk.NewButtonWithLabel("Save Settings")
	saveBtn.AddCSSClass("suggested-action")
	saveBtn.SetVAlign(gtk.AlignCenter)
	saveBtn.ConnectClicked(func() {
		newDir := strings.TrimSpace(dirEntry.Text())
		if newDir != "" {
			sv.cfg.ProjectsDir = newDir
		}
		newTLD := strings.Trim(strings.TrimSpace(tldEntry.Text()), ".")
		if newTLD != "" {
			sv.cfg.TLD = strings.ToLower(newTLD)
		}
		sv.cfg.HTTPPort = int(httpSpin.Value())
		sv.cfg.HTTPSPort = int(httpsSpin.Value())
		sv.cfg.IdleSleepMinutes = int(phpSleepSpin.Value())
		sv.cfg.DBSleepMinutes = int(dbSleepSpin.Value())

		if err := sv.cfg.Save(); err != nil {
			sv.notifyToast(fmt.Sprintf("Failed to save settings: %v", err))
			return
		}
		_ = sv.cfg.EnsureDirectories()
		sv.notifyToast("Settings saved to config.toml")
	})
	saveRow.AddSuffix(saveBtn)
	generalGroup.Add(saveRow)
	prefPage.Add(generalGroup)

	// 5. Isolated XDG Storage & Full Uninstallation
	uninstallGroup := adw.NewPreferencesGroup()
	uninstallGroup.SetTitle("Isolated Storage &amp; Uninstallation")
	uninstallGroup.SetDescription(fmt.Sprintf(
		"Data: %s • Config: %s",
		sv.cfg.Paths.DataDir,
		sv.cfg.Paths.ConfigDir,
	))

	uninstallRow := adw.NewActionRow()
	uninstallRow.SetTitle("Uninstall Sentra")
	uninstallRow.SetSubtitle("Stops workers, removes system Root CA and /etc/hosts entries, and deletes XDG directories while preserving ~/WebProjects")

	uninstallBtn := gtk.NewButtonWithLabel("Uninstall...")
	uninstallBtn.AddCSSClass("destructive-action")
	uninstallBtn.SetVAlign(gtk.AlignCenter)
	uninstallBtn.ConnectClicked(func() {
		sv.openUninstallConfirmation()
	})
	uninstallRow.AddSuffix(uninstallBtn)
	uninstallGroup.Add(uninstallRow)
	prefPage.Add(uninstallGroup)

	sv.contentBox.Append(prefPage)
}

func (sv *SettingsView) runTrustCA(install bool) {
	if sv.certs == nil {
		return
	}
	go func() {
		var err error
		if install {
			err = sv.certs.InstallSystemTrust()
		} else {
			err = sv.certs.RemoveSystemTrust()
		}

		glib.IdleAdd(func() {
			sv.Refresh()
			if err != nil {
				sv.notifyToast(err.Error())
				return
			}
			if install {
				sv.notifyToast("Sentra Local Root CA trusted by Fedora")
			} else {
				sv.notifyToast("Sentra Local Root CA removed from system trust store")
			}
		})
	}()
}

func (sv *SettingsView) runSyncHosts() {
	if sv.hosts == nil {
		return
	}
	projects, err := sv.store.ListProjects()
	if err != nil {
		sv.notifyToast(fmt.Sprintf("Failed to read projects: %v", err))
		return
	}

	activeCount := 0
	for _, p := range projects {
		if p.IsRunning && strings.TrimSpace(p.Domain) != "" {
			activeCount++
		}
	}
	if activeCount == 0 {
		sv.notifyToast("No active projects found. Create or enable a project in Projects first.")
		return
	}

	go func() {
		syncErr := sv.hosts.SyncProjects(projects)
		glib.IdleAdd(func() {
			if syncErr != nil {
				sv.notifyToast(syncErr.Error())
			} else {
				sv.notifyToast(fmt.Sprintf("/etc/hosts updated with %d project domain(s)", activeCount))
			}
		})
	}()
}

func (sv *SettingsView) openUninstallConfirmation() {
	dialog := gtk.NewWindow()
	dialog.SetTitle("Confirm Clean Uninstallation")
	dialog.SetModal(true)
	dialog.SetDefaultSize(460, 230)
	dialog.SetResizable(false)

	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()
	header.SetShowEndTitleButtons(false)

	cancelBtn := gtk.NewButtonWithLabel("Cancel")
	cancelBtn.ConnectClicked(func() {
		dialog.Close()
	})
	header.PackStart(cancelBtn)

	confirmBtn := gtk.NewButtonWithLabel("Remove All Sentra Data")
	confirmBtn.AddCSSClass("destructive-action")
	header.PackEnd(confirmBtn)

	toolbar.AddTopBar(header)

	body := gtk.NewBox(gtk.OrientationVertical, 12)
	body.AddCSSClass("view-container")

	msg := gtk.NewLabel(fmt.Sprintf(
		"This action will stop all active PHP-FPM workers, remove Sentra's Root CA from Fedora's trust store, clean Sentra entries from /etc/hosts, and delete:\n\n• %s\n• %s\n\nYour project files in %s will not be touched.",
		sv.cfg.Paths.DataDir,
		sv.cfg.Paths.ConfigDir,
		sv.cfg.ProjectsDir,
	))
	msg.SetWrap(true)
	msg.SetXAlign(0)
	body.Append(msg)

	toolbar.SetContent(body)
	dialog.SetChild(toolbar)

	confirmBtn.ConnectClicked(func() {
		confirmBtn.SetSensitive(false)
		go func() {
			if sv.valkeySup != nil {
				_ = sv.valkeySup.Stop()
			}
			if sv.supervisor != nil {
				sv.supervisor.StopAllWorkers()
			}
			if sv.certs != nil {
				_ = sv.certs.RemoveSystemTrust()
			}
			if sv.hosts != nil {
				_ = sv.hosts.Clean()
			}
			_ = sv.store.Close()
			_ = os.RemoveAll(sv.cfg.Paths.DataDir)
			_ = os.RemoveAll(sv.cfg.Paths.ConfigDir)

			if homeDir, err := os.UserHomeDir(); err == nil {
				_ = os.Remove(filepath.Join(homeDir, ".local", "share", "applications", "id.sentra.DevSuite.desktop"))
				_ = os.Remove(filepath.Join(homeDir, ".local", "share", "icons", "hicolor", "scalable", "apps", "id.sentra.DevSuite.svg"))
				_ = os.Remove(filepath.Join(homeDir, ".config", "fish", "conf.d", "sentra.fish"))
			}

			glib.IdleAdd(func() {
				dialog.Close()
				if sv.onQuitApp != nil {
					sv.onQuitApp()
				} else {
					os.Exit(0)
				}
			})
		}()
	})

	dialog.Present()
}

func parsePortOrDefault(text string, fallback int) int {
	val, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || val < 1 || val > 65535 {
		return fallback
	}
	return val
}