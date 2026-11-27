package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"sentra/internal/config"
	"sentra/internal/proxy"
	"sentra/internal/store"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// ProjectsView renders registered local web projects with browser, terminal, folder, and active controls.
type ProjectsView struct {
	root        *adw.ToolbarView
	contentBox  *gtk.Box
	cfg         *config.Config
	store       *store.Store
	scanner     *proxy.Scanner
	certs       *proxy.CertManager
	hosts       *proxy.HostsManager
	notifyToast func(string)
}

// NewProjectsView creates the interactive Projects screen.
func NewProjectsView(
	cfg *config.Config,
	st *store.Store,
	scanner *proxy.Scanner,
	certs *proxy.CertManager,
	hosts *proxy.HostsManager,
	notify func(string),
) *ProjectsView {
	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()

	addBtn := gtk.NewButtonFromIconName("list-add-symbolic")
	addBtn.SetTooltipText("Create New Project")
	header.PackStart(addBtn)

	scanBtn := gtk.NewButtonFromIconName("view-refresh-symbolic")
	scanBtn.SetTooltipText("Rescan Projects Directory")
	header.PackEnd(scanBtn)

	toolbar.AddTopBar(header)

	scroll := gtk.NewScrolledWindow()
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetVExpand(true)

	contentBox := gtk.NewBox(gtk.OrientationVertical, 0)
	contentBox.SetVExpand(true)
	contentBox.SetHExpand(true)
	scroll.SetChild(contentBox)
	toolbar.SetContent(scroll)

	pv := &ProjectsView{
		root:        toolbar,
		contentBox:  contentBox,
		cfg:         cfg,
		store:       st,
		scanner:     scanner,
		certs:       certs,
		hosts:       hosts,
		notifyToast: notify,
	}

	addBtn.ConnectClicked(func() {
		pv.openNewProjectDialog()
	})

	scanBtn.ConnectClicked(func() {
		if pv.scanner != nil {
			_, _ = pv.scanner.Scan()
		}
		pv.Refresh()
		pv.notifyToast("Workspace projects rescanned")
	})

	pv.Refresh()
	return pv
}

// Widget returns the root widget for embedding in the main stack.
func (pv *ProjectsView) Widget() gtk.Widgetter {
	return pv.root
}

// Refresh reloads project rows from SQLite.
func (pv *ProjectsView) Refresh() {
	for child := pv.contentBox.FirstChild(); child != nil; child = pv.contentBox.FirstChild() {
		pv.contentBox.Remove(child)
	}

	projects, err := pv.store.ListProjects()
	if err != nil {
		status := adw.NewStatusPage()
		status.SetIconName("dialog-error-symbolic")
		status.SetTitle("Failed to Load Projects")
		status.SetDescription(err.Error())
		status.SetVExpand(true)
		pv.contentBox.Append(status)
		return
	}

	var visibleProjects []store.Project
	for _, p := range projects {
		if p.Name == "sentra-db" {
			continue
		}
		visibleProjects = append(visibleProjects, p)
	}

	if len(visibleProjects) == 0 {
		status := adw.NewStatusPage()
		status.SetIconName("folder-symbolic")
		status.SetTitle("No Local Projects")
		status.SetDescription(fmt.Sprintf("Click + to scaffold a project in %s", pv.cfg.ProjectsDir))
		status.SetVExpand(true)
		pv.contentBox.Append(status)
		return
	}

	prefPage := adw.NewPreferencesPage()
	group := adw.NewPreferencesGroup()
	group.SetTitle("Workspace Sites")
	group.SetDescription(fmt.Sprintf("Serving %s via local HTTPS (:%d) and HTTP (:%d)", pv.cfg.ProjectsDir, pv.cfg.HTTPSPort, pv.cfg.HTTPPort))

	for _, item := range visibleProjects {
		proj := item
		row := adw.NewActionRow()
		row.SetTitle(proj.Name)

		targetURL := fmt.Sprintf("https://%s:%d", proj.Domain, pv.cfg.HTTPSPort)
		if !proj.HTTPSEnabled {
			targetURL = fmt.Sprintf("http://%s:%d", proj.Domain, pv.cfg.HTTPPort)
		}
		row.SetSubtitle(fmt.Sprintf("%s - %s", targetURL, proj.Path))

		openBrowserBtn := gtk.NewButtonFromIconName("web-browser-symbolic")
		openBrowserBtn.SetTooltipText("Open in Browser")
		openBrowserBtn.SetVAlign(gtk.AlignCenter)
		openBrowserBtn.ConnectClicked(func() {
			_ = exec.Command("xdg-open", targetURL).Start()
		})
		row.AddSuffix(openBrowserBtn)

		openTermBtn := gtk.NewButtonFromIconName("utilities-terminal-symbolic")
		openTermBtn.SetTooltipText("Open Project in Terminal")
		openTermBtn.SetVAlign(gtk.AlignCenter)
		openTermBtn.ConnectClicked(func() {
			if err := launchProjectTerminal(proj.Path); err != nil {
				pv.notifyToast(fmt.Sprintf("Terminal launch failed: %v", err))
			}
		})
		row.AddSuffix(openTermBtn)

		openFolderBtn := gtk.NewButtonFromIconName("folder-open-symbolic")
		openFolderBtn.SetTooltipText("Open Project Folder")
		openFolderBtn.SetVAlign(gtk.AlignCenter)
		openFolderBtn.ConnectClicked(func() {
			_ = exec.Command("xdg-open", proj.Path).Start()
		})
		row.AddSuffix(openFolderBtn)

		activeSwitch := gtk.NewSwitch()
		activeSwitch.SetActive(proj.IsRunning)
		activeSwitch.SetVAlign(gtk.AlignCenter)
		activeSwitch.SetTooltipText("Enable or pause virtual host")
		activeSwitch.ConnectStateSet(func(state bool) bool {
			go func() {
				_ = pv.setProjectRunning(proj.Name, state)
				if pv.cfg.AutoSyncHosts && pv.hosts != nil {
					if latest, listErr := pv.store.ListProjects(); listErr == nil {
						_ = pv.hosts.SyncProjects(latest)
					}
				}
				glib.IdleAdd(func() {
					pv.Refresh()
				})
			}()
			return false
		})
		row.AddSuffix(activeSwitch)

		group.Add(row)
	}

	prefPage.Add(group)
	pv.contentBox.Append(prefPage)
}

func (pv *ProjectsView) setProjectRunning(name string, running bool) error {
	projects, err := pv.store.ListProjects()
	if err != nil {
		return err
	}
	for i := range projects {
		if projects[i].Name == name {
			projects[i].IsRunning = running
			break
		}
	}
	if pv.scanner != nil {
		_, err = pv.scanner.Scan()
	}
	return err
}

func (pv *ProjectsView) openNewProjectDialog() {
	dialog := gtk.NewWindow()
	dialog.SetTitle("New Local Project")
	dialog.SetModal(true)
	dialog.SetDefaultSize(420, 240)
	dialog.SetResizable(false)

	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()
	header.SetShowEndTitleButtons(false)

	cancelBtn := gtk.NewButtonWithLabel("Cancel")
	cancelBtn.ConnectClicked(func() {
		dialog.Close()
	})
	header.PackStart(cancelBtn)

	createBtn := gtk.NewButtonWithLabel("Create")
	createBtn.AddCSSClass("suggested-action")
	header.PackEnd(createBtn)

	toolbar.AddTopBar(header)

	body := gtk.NewBox(gtk.OrientationVertical, 12)
	body.AddCSSClass("view-container")

	nameLabel := gtk.NewLabel("Project Name (subdomain)")
	nameLabel.SetXAlign(0)
	nameEntry := gtk.NewEntry()
	nameEntry.SetPlaceholderText("e.g. demo")

	tplLabel := gtk.NewLabel("Starter Template")
	tplLabel.SetXAlign(0)
	tplDrop := gtk.NewDropDownFromStrings([]string{"PHP App", "Static HTML"})
	tplDrop.SetSelected(0)

	body.Append(nameLabel)
	body.Append(nameEntry)
	body.Append(tplLabel)
	body.Append(tplDrop)

	toolbar.SetContent(body)
	dialog.SetChild(toolbar)

	createBtn.ConnectClicked(func() {
		rawName := strings.ToLower(strings.TrimSpace(nameEntry.Text()))
		if rawName == "" {
			pv.notifyToast("Project name cannot be empty")
			return
		}
		projDir := filepath.Join(pv.cfg.ProjectsDir, rawName)
		if err := os.MkdirAll(projDir, 0o755); err != nil {
			pv.notifyToast(fmt.Sprintf("Failed to create folder: %v", err))
			return
		}

		if tplDrop.Selected() == 0 {
			indexPHP := fmt.Sprintf("<?php\necho '<h1>%s</h1><p>Running on PHP ' . PHP_VERSION . ' via Sentra.</p>';\n", rawName)
			_ = os.WriteFile(filepath.Join(projDir, "index.php"), []byte(indexPHP), 0o644)
		} else {
			indexHTML := fmt.Sprintf("<!doctype html><h1>%s</h1><p>Served statically via Sentra.</p>\n", rawName)
			_ = os.WriteFile(filepath.Join(projDir, "index.html"), []byte(indexHTML), 0o644)
		}

		domain := fmt.Sprintf("%s.%s", rawName, strings.Trim(pv.cfg.TLD, "."))
		if pv.certs != nil {
			_, _ = pv.certs.LoadOrIssueDomainCert(domain)
		}

		var scanned []store.Project
		if pv.scanner != nil {
			scanned, _ = pv.scanner.Scan()
		}

		dialog.Close()
		pv.Refresh()

		if pv.cfg.AutoSyncHosts && pv.hosts != nil {
			go func() {
				if syncErr := pv.hosts.SyncProjects(scanned); syncErr != nil {
					glib.IdleAdd(func() {
						pv.notifyToast(syncErr.Error())
					})
				}
			}()
		}

		pv.notifyToast(fmt.Sprintf("Project %s ready at https://%s:%d", rawName, domain, pv.cfg.HTTPSPort))
	})

	dialog.Present()
}

func launchProjectTerminal(projectPath string) error {
	type termSpec struct {
		bin  string
		args []string
	}

	candidates := []termSpec{
		{bin: "ptyxis", args: []string{"--working-directory", projectPath}},
		{bin: "gnome-terminal", args: []string{"--working-directory=" + projectPath}},
		{bin: "kgx", args: []string{"--working-directory=" + projectPath}},
		{bin: "xfce4-terminal", args: []string{"--working-directory=" + projectPath}},
		{bin: "alacritty", args: []string{"--working-directory", projectPath}},
		{bin: "kitty", args: []string{"--directory", projectPath}},
	}

	for _, cand := range candidates {
		if binPath, err := exec.LookPath(cand.bin); err == nil {
			cmd := exec.Command(binPath, cand.args...)
			cmd.Dir = projectPath
			return cmd.Start()
		}
	}

	return fmt.Errorf("no supported terminal emulator found (ptyxis / gnome-terminal)")
}