package ui

import (
	"context"
	"fmt"

	"sentra/internal/config"
	"sentra/internal/runtime"
	"sentra/internal/store"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// RuntimesView presents isolated PHP, Composer, and Node.js runtime channels with install, rollback, and worker controls.
type RuntimesView struct {
	root        *adw.ToolbarView
	contentBox  *gtk.Box
	checkBtn    *gtk.Button
	cfg         *config.Config
	store       *store.Store
	installer   *runtime.Installer
	supervisor  *runtime.Supervisor
	notifyToast func(string)

	progressState map[string]runtime.ProgressEvent
}

// NewRuntimesView initializes the Runtimes management screen.
func NewRuntimesView(
	cfg *config.Config,
	st *store.Store,
	inst *runtime.Installer,
	sup *runtime.Supervisor,
	notify func(string),
) *RuntimesView {
	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()

	checkBtn := gtk.NewButtonFromIconName("view-refresh-symbolic")
	checkBtn.SetTooltipText("Check upstream runtime updates")
	header.PackEnd(checkBtn)

	toolbar.AddTopBar(header)

	scroll := gtk.NewScrolledWindow()
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetVExpand(true)

	contentBox := gtk.NewBox(gtk.OrientationVertical, 0)
	contentBox.SetVExpand(true)
	contentBox.SetHExpand(true)
	scroll.SetChild(contentBox)
	toolbar.SetContent(scroll)

	rv := &RuntimesView{
		root:          toolbar,
		contentBox:    contentBox,
		checkBtn:      checkBtn,
		cfg:           cfg,
		store:         st,
		installer:     inst,
		supervisor:    sup,
		notifyToast:   notify,
		progressState: make(map[string]runtime.ProgressEvent),
	}

	checkBtn.ConnectClicked(func() {
		rv.triggerUpdateCheck()
	})

	rv.Refresh()
	return rv
}

// Widget returns the root widget for embedding in the main stack.
func (rv *RuntimesView) Widget() gtk.Widgetter {
	return rv.root
}

// Refresh rebuilds runtime slot rows and system toolchain rows from current state.
func (rv *RuntimesView) Refresh() {
	for child := rv.contentBox.FirstChild(); child != nil; child = rv.contentBox.FirstChild() {
		rv.contentBox.Remove(child)
	}

	runtimes, err := rv.store.ListRuntimes()
	if err != nil {
		status := adw.NewStatusPage()
		status.SetIconName("dialog-error-symbolic")
		status.SetTitle("Failed to Load Runtimes")
		status.SetDescription(err.Error())
		status.SetVExpand(true)
		rv.contentBox.Append(status)
		return
	}

	prefPage := adw.NewPreferencesPage()

	group := adw.NewPreferencesGroup()
	group.SetTitle("Isolated Web Runtimes")
	group.SetDescription(fmt.Sprintf("Managed inside %s without modifying system packages.", rv.cfg.Paths.RuntimesDir))

	for _, rt := range runtimes {
		runtimeItem := rt
		row := rv.buildRuntimeRow(runtimeItem)
		group.Add(row)
	}

	prefPage.Add(group)

	if rv.supervisor != nil {
		toolchains := rv.supervisor.DetectSystemToolchains()
		if len(toolchains) > 0 {
			sysGroup := adw.NewPreferencesGroup()
			sysGroup.SetTitle("Host System Toolchains")
			sysGroup.SetDescription("Detected read-only system binaries available on PATH.")

			for _, tc := range toolchains {
				tcRow := adw.NewActionRow()
				tcRow.SetTitle(tc.Name)
				tcRow.SetSubtitle(tc.Path)

				badge := gtk.NewLabel("System")
				badge.AddCSSClass("monospace-badge")
				badge.SetVAlign(gtk.AlignCenter)
				tcRow.AddSuffix(badge)

				sysGroup.Add(tcRow)
			}
			prefPage.Add(sysGroup)
		}
	}

	rv.contentBox.Append(prefPage)
}

func (rv *RuntimesView) buildRuntimeRow(rt store.Runtime) *adw.ActionRow {
	row := adw.NewActionRow()
	row.SetTitle(rt.DisplayName)

	prog, isInstalling := rv.progressState[rt.Channel]
	if isInstalling {
		row.SetSubtitle(prog.Detail)

		pbar := gtk.NewProgressBar()
		pbar.SetFraction(prog.Fraction)
		pbar.SetShowText(true)
		pbar.SetText(fmt.Sprintf("%.0f%%", prog.Fraction*100))
		pbar.SetVAlign(gtk.AlignCenter)
		pbar.SetSizeRequest(160, -1)
		row.AddSuffix(pbar)
		return row
	}

	hasUpdate := rt.Installed && rt.LatestVersion != "" && rt.LatestVersion != rt.InstalledVersion

	if !rt.Installed {
		row.SetSubtitle(fmt.Sprintf("Not installed • Latest release: v%s", rt.LatestVersion))
	} else {
		sub := fmt.Sprintf("Installed v%s • %d MB", rt.InstalledVersion, rt.SizeMB)
		if hasUpdate {
			sub += fmt.Sprintf(" • Update available: v%s", rt.LatestVersion)
		}
		if rt.PreviousVersion != "" {
			sub += fmt.Sprintf(" • Previous: v%s", rt.PreviousVersion)
		}
		row.SetSubtitle(sub)
	}

	if rt.Installed {
		pillText := "Installed"
		pillClass := "status-pill-active"
		if rt.Kind == "php" {
			if rt.WorkerRunning {
				pillText = fmt.Sprintf("FPM PID %d", rt.WorkerPID)
				pillClass = "status-pill-active"
			} else {
				pillText = "FPM Idle"
				pillClass = "status-pill-idle"
			}
		}
		pill := gtk.NewLabel(pillText)
		pill.AddCSSClass("status-pill")
		pill.AddCSSClass(pillClass)
		pill.SetVAlign(gtk.AlignCenter)
		row.AddSuffix(pill)
	}

	if rt.Installed && rt.Kind == "php" && rv.supervisor != nil {
		workerLabel := "Start FPM"
		if rt.WorkerRunning {
			workerLabel = "Stop FPM"
		}
		workerBtn := gtk.NewButtonWithLabel(workerLabel)
		workerBtn.SetVAlign(gtk.AlignCenter)
		workerBtn.ConnectClicked(func() {
			rv.togglePHPWorker(rt.Channel, rt.WorkerRunning)
		})
		row.AddSuffix(workerBtn)
	}

	if !rt.Installed || hasUpdate {
		btnLabel := "Install"
		if hasUpdate {
			btnLabel = fmt.Sprintf("Update v%s", rt.LatestVersion)
		}
		installBtn := gtk.NewButtonWithLabel(btnLabel)
		installBtn.AddCSSClass("suggested-action")
		installBtn.SetVAlign(gtk.AlignCenter)
		installBtn.ConnectClicked(func() {
			rv.startInstall(rt.Channel)
		})
		row.AddSuffix(installBtn)
	}

	if rt.Installed && rt.PreviousVersion != "" {
		rollbackBtn := gtk.NewButtonFromIconName("edit-undo-symbolic")
		rollbackBtn.SetTooltipText(fmt.Sprintf("Rollback to v%s", rt.PreviousVersion))
		rollbackBtn.SetVAlign(gtk.AlignCenter)
		rollbackBtn.ConnectClicked(func() {
			rv.performRollback(rt.Channel)
		})
		row.AddSuffix(rollbackBtn)
	}

	if rt.Installed {
		uninstallBtn := gtk.NewButtonFromIconName("user-trash-symbolic")
		uninstallBtn.SetTooltipText(fmt.Sprintf("Uninstall %s", rt.DisplayName))
		uninstallBtn.AddCSSClass("destructive-action")
		uninstallBtn.SetVAlign(gtk.AlignCenter)
		uninstallBtn.ConnectClicked(func() {
			rv.performUninstall(rt.Channel, rt.DisplayName)
		})
		row.AddSuffix(uninstallBtn)
	}

	return row
}

func (rv *RuntimesView) triggerUpdateCheck() {
	if rv.installer == nil {
		return
	}
	rv.checkBtn.SetSensitive(false)
	rv.notifyToast("Checking upstream runtime manifests...")

	go func() {
		updates, err := rv.installer.CheckAllUpdates(context.Background())
		glib.IdleAdd(func() {
			rv.checkBtn.SetSensitive(true)
			rv.Refresh()
			if err != nil {
				rv.notifyToast(fmt.Sprintf("Update check warning: %v", err))
				return
			}
			if updates > 0 {
				rv.notifyToast(fmt.Sprintf("%d runtime update(s) available", updates))
			} else {
				rv.notifyToast("Runtime manifests are up to date")
			}
		})
	}()
}

func (rv *RuntimesView) startInstall(channel string) {
	if rv.installer == nil {
		return
	}
	rv.progressState[channel] = runtime.ProgressEvent{
		Channel:  channel,
		Stage:    "starting",
		Fraction: 0.02,
		Detail:   "Preparing installation...",
	}
	rv.Refresh()

	go func() {
		err := rv.installer.InstallOrUpgrade(context.Background(), channel, func(ev runtime.ProgressEvent) {
			glib.IdleAdd(func() {
				if ev.Stage == "completed" || ev.Stage == "error" {
					delete(rv.progressState, channel)
				} else {
					rv.progressState[channel] = ev
				}
				rv.Refresh()
			})
		})

		glib.IdleAdd(func() {
			delete(rv.progressState, channel)
			rv.Refresh()
			if err != nil {
				rv.notifyToast(fmt.Sprintf("Installation failed: %v", err))
			} else {
				rv.notifyToast(fmt.Sprintf("Runtime %s installed successfully", channel))
			}
		})
	}()
}

func (rv *RuntimesView) togglePHPWorker(channel string, currentlyRunning bool) {
	go func() {
		var err error
		if currentlyRunning {
			err = rv.supervisor.StopPHPWorker(channel)
		} else {
			err = rv.supervisor.StartPHPWorker(channel)
		}

		glib.IdleAdd(func() {
			rv.Refresh()
			if err != nil {
				rv.notifyToast(fmt.Sprintf("PHP-FPM error: %v", err))
				return
			}
			if currentlyRunning {
				rv.notifyToast(fmt.Sprintf("Stopped PHP %s FPM worker", channel))
			} else {
				rv.notifyToast(fmt.Sprintf("Started PHP %s FPM worker", channel))
			}
		})
	}()
}

func (rv *RuntimesView) performRollback(channel string) {
	go func() {
		err := rv.installer.Rollback(channel)
		glib.IdleAdd(func() {
			rv.Refresh()
			if err != nil {
				rv.notifyToast(fmt.Sprintf("Rollback failed: %v", err))
			} else {
				rv.notifyToast(fmt.Sprintf("Rolled back %s to previous version", channel))
			}
		})
	}()
}

func (rv *RuntimesView) performUninstall(channel, displayName string) {
	go func() {
		err := rv.installer.Uninstall(channel)
		glib.IdleAdd(func() {
			rv.Refresh()
			if err != nil {
				rv.notifyToast(fmt.Sprintf("Uninstall failed: %v", err))
			} else {
				rv.notifyToast(fmt.Sprintf("%s uninstalled cleanly", displayName))
			}
		})
	}()
}