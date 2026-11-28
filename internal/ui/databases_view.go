package ui

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"sentra/internal/config"
	"sentra/internal/db"
	"sentra/internal/store"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// DatabasesView displays project SQLite files, isolated MariaDB and Valkey controls, Web UI launcher, and Time-Machine snapshots.
type DatabasesView struct {
	root        *adw.ToolbarView
	contentBox  *gtk.Box
	cfg         *config.Config
	store       *store.Store
	supervisor  *db.Supervisor
	valkeySup   *db.ValkeySupervisor
	timeMachine *db.TimeMachine
	webUI       *db.WebUIManager
	notifyToast func(string)
}

// NewDatabasesView builds the interactive Databases and Time-Machine view.
func NewDatabasesView(
	cfg *config.Config,
	st *store.Store,
	sup *db.Supervisor,
	valkeySup *db.ValkeySupervisor,
	tm *db.TimeMachine,
	webUI *db.WebUIManager,
	notify func(string),
) *DatabasesView {
	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()

	webUIBtn := gtk.NewButtonWithLabel("Open Web UI")
	webUIBtn.AddCSSClass("suggested-action")
	webUIBtn.SetTooltipText("Open Sentra Database Studio in browser")
	header.PackStart(webUIBtn)

	refreshBtn := gtk.NewButtonFromIconName("view-refresh-symbolic")
	refreshBtn.SetTooltipText("Refresh database status and snapshots")
	header.PackEnd(refreshBtn)

	toolbar.AddTopBar(header)

	scroll := gtk.NewScrolledWindow()
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetVExpand(true)

	contentBox := gtk.NewBox(gtk.OrientationVertical, 0)
	contentBox.SetVExpand(true)
	contentBox.SetHExpand(true)
	scroll.SetChild(contentBox)
	toolbar.SetContent(scroll)

	dv := &DatabasesView{
		root:        toolbar,
		contentBox:  contentBox,
		cfg:         cfg,
		store:       st,
		supervisor:  sup,
		valkeySup:   valkeySup,
		timeMachine: tm,
		webUI:       webUI,
		notifyToast: notify,
	}

	webUIBtn.ConnectClicked(func() {
		if dv.webUI == nil {
			return
		}
		webUIBtn.SetSensitive(false)
		go func() {
			targetURL, err := dv.webUI.Prepare()
			glib.IdleAdd(func() {
				webUIBtn.SetSensitive(true)
				if err != nil {
					dv.notifyToast(fmt.Sprintf("Web UI setup failed: %v", err))
					return
				}
				_ = exec.Command("xdg-open", targetURL).Start()
				dv.notifyToast(fmt.Sprintf("Opened Database Studio at %s", targetURL))
			})
		}()
	})

	refreshBtn.ConnectClicked(func() {
		if dv.supervisor != nil {
			dv.supervisor.ReconcileMariaDB()
		}
		if dv.valkeySup != nil {
			dv.valkeySup.Reconcile()
		}
		dv.Refresh()
		dv.notifyToast("Database & cache status refreshed")
	})

	dv.Refresh()
	return dv
}

// Widget returns the root widget for embedding in the main stack.
func (dv *DatabasesView) Widget() gtk.Widgetter {
	return dv.root
}

// Refresh rebuilds the database engine rows, discovered databases, and snapshot list.
func (dv *DatabasesView) Refresh() {
	for child := dv.contentBox.FirstChild(); child != nil; child = dv.contentBox.FirstChild() {
		dv.contentBox.Remove(child)
	}

	prefPage := adw.NewPreferencesPage()

	// 0. Web Database Studio Launcher
	studioURL := fmt.Sprintf("https://db.%s:%d", dv.cfg.TLD, dv.cfg.HTTPSPort)
	if dv.cfg.HTTPSPort == 443 {
		studioURL = fmt.Sprintf("https://db.%s", dv.cfg.TLD)
	}

	studioGroup := adw.NewPreferencesGroup()
	studioGroup.SetTitle("Web Database Studio")
	studioGroup.SetDescription("Inspect schemas, browse tables, and run SQL queries across SQLite and MariaDB.")

	studioRow := adw.NewActionRow()
	studioRow.SetTitle("Sentra Database Studio")
	studioRow.SetSubtitle(studioURL)

	openStudioBtn := gtk.NewButtonWithLabel("Open Web Studio")
	openStudioBtn.AddCSSClass("suggested-action")
	openStudioBtn.SetVAlign(gtk.AlignCenter)
	studioDomain := fmt.Sprintf("db.%s", dv.cfg.TLD)
	openStudioBtn.ConnectClicked(func() {
		go func() {
			hostsData, err := os.ReadFile("/etc/hosts")
			if err == nil && !strings.Contains(string(hostsData), studioDomain) {
				cmd := exec.Command("pkexec", "sh", "-c", fmt.Sprintf("echo '127.0.0.1 %s' >> /etc/hosts", studioDomain))
				_ = cmd.Run()
			}
			_ = exec.Command("xdg-open", studioURL).Start()
		}()
	})
	studioRow.AddSuffix(openStudioBtn)
	studioGroup.Add(studioRow)
	prefPage.Add(studioGroup)

	// 1. Database & In-Memory Cache Engines
	enginesGroup := adw.NewPreferencesGroup()
	enginesGroup.SetTitle("Database &amp; Cache Engines")
	enginesGroup.SetDescription("Zero-configuration project SQLite paired with on-demand user-space MariaDB and Valkey/Redis.")

	sqliteRow := adw.NewActionRow()
	sqliteRow.SetTitle("Embedded SQLite")
	sqliteRow.SetSubtitle("File-based project databases inside each project's database/ folder")

	sqlitePill := gtk.NewLabel("Ready")
	sqlitePill.AddCSSClass("status-pill")
	sqlitePill.AddCSSClass("status-pill-active")
	sqlitePill.SetVAlign(gtk.AlignCenter)
	sqliteRow.AddSuffix(sqlitePill)

	newSQLiteBtn := gtk.NewButtonWithLabel("New SQLite DB")
	newSQLiteBtn.SetVAlign(gtk.AlignCenter)
	newSQLiteBtn.ConnectClicked(func() {
		dv.openCreateSQLiteDialog()
	})
	sqliteRow.AddSuffix(newSQLiteBtn)
	enginesGroup.Add(sqliteRow)

	mariaRow := adw.NewActionRow()
	mariaRow.SetTitle("Isolated MariaDB Server")

	var mariaSvc *store.DBService
	if svc, err := dv.store.GetDBService("MariaDB"); err == nil {
		mariaSvc = svc
	}

	mariaRunning := mariaSvc != nil && mariaSvc.IsRunning
	mariaState := "Stopped"
	mariaClass := "status-pill-idle"
	mariaSub := fmt.Sprintf("127.0.0.1:%d • %s", dv.cfg.MariaDBPort, dv.cfg.Paths.MariaDBDataDir)

	if mariaRunning {
		mariaState = fmt.Sprintf("PID %d • %d MB", mariaSvc.PID, mariaSvc.MemoryMB)
		mariaClass = "status-pill-active"
	}

	mariaRow.SetSubtitle(mariaSub)
	mariaPill := gtk.NewLabel(mariaState)
	mariaPill.AddCSSClass("status-pill")
	mariaPill.AddCSSClass(mariaClass)
	mariaPill.SetVAlign(gtk.AlignCenter)
	mariaRow.AddSuffix(mariaPill)

	if mariaRunning {
		newMariaDBBtn := gtk.NewButtonWithLabel("New Schema")
		newMariaDBBtn.SetVAlign(gtk.AlignCenter)
		newMariaDBBtn.ConnectClicked(func() {
			dv.openCreateMariaDBDialog()
		})
		mariaRow.AddSuffix(newMariaDBBtn)
	}

	toggleLabel := "Start"
	if mariaRunning {
		toggleLabel = "Stop"
	}
	mariaToggleBtn := gtk.NewButtonWithLabel(toggleLabel)
	if !mariaRunning {
		mariaToggleBtn.AddCSSClass("suggested-action")
	}
	mariaToggleBtn.SetVAlign(gtk.AlignCenter)
	mariaToggleBtn.ConnectClicked(func() {
		mariaToggleBtn.SetSensitive(false)
		dv.toggleMariaDB(mariaRunning)
	})
	mariaRow.AddSuffix(mariaToggleBtn)
	enginesGroup.Add(mariaRow)

	// Isolated Valkey / Redis row
	valkeyRow := adw.NewActionRow()
	valkeyRow.SetTitle("Isolated Valkey / Redis Cache")

	valkeyRunning := false
	valkeyState := "Stopped"
	valkeyClass := "status-pill-idle"
	valkeyPort := 6379
	valkeyDir := ""

	if dv.valkeySup != nil {
		st := dv.valkeySup.Status()
		valkeyRunning = st.Running
		valkeyPort = st.Port
		valkeyDir = st.DataDir
		if st.Running {
			valkeyState = fmt.Sprintf("PID %d • %d MB", st.PID, st.MemoryMB)
			valkeyClass = "status-pill-active"
		}
	}

	valkeyRow.SetSubtitle(fmt.Sprintf("127.0.0.1:%d • %s", valkeyPort, valkeyDir))
	valkeyPill := gtk.NewLabel(valkeyState)
	valkeyPill.AddCSSClass("status-pill")
	valkeyPill.AddCSSClass(valkeyClass)
	valkeyPill.SetVAlign(gtk.AlignCenter)
	valkeyRow.AddSuffix(valkeyPill)

	if valkeyRunning {
		flushBtn := gtk.NewButtonWithLabel("Flush Cache")
		flushBtn.SetVAlign(gtk.AlignCenter)
		flushBtn.ConnectClicked(func() {
			flushBtn.SetSensitive(false)
			dv.flushValkey()
		})
		valkeyRow.AddSuffix(flushBtn)
	}

	valkeyBtnLabel := "Start"
	if valkeyRunning {
		valkeyBtnLabel = "Stop"
	}
	valkeyToggleBtn := gtk.NewButtonWithLabel(valkeyBtnLabel)
	if !valkeyRunning {
		valkeyToggleBtn.AddCSSClass("suggested-action")
	}
	valkeyToggleBtn.SetVAlign(gtk.AlignCenter)
	valkeyToggleBtn.ConnectClicked(func() {
		valkeyToggleBtn.SetSensitive(false)
		dv.toggleValkey(valkeyRunning)
	})
	valkeyRow.AddSuffix(valkeyToggleBtn)
	enginesGroup.Add(valkeyRow)

	prefPage.Add(enginesGroup)

	// 2. Active Project & MariaDB Databases
	activeGroup := adw.NewPreferencesGroup()
	activeGroup.SetTitle("Discovered Databases")
	activeGroup.SetDescription("Create compressed .sql.zst Time-Machine snapshots before running migrations.")

	hasAnyDB := false

	if dv.supervisor != nil {
		if sqliteDBs, err := dv.supervisor.DiscoverSQLiteDatabases(); err == nil {
			for _, item := range sqliteDBs {
				hasAnyDB = true
				dbItem := item
				row := adw.NewActionRow()
				row.SetTitle(fmt.Sprintf("%s / %s", dbItem.ProjectName, dbItem.DBName))
				row.SetSubtitle(fmt.Sprintf("SQLite • %s • %s", dbItem.SizeLabel, dbItem.Path))

				snapBtn := gtk.NewButtonWithLabel("Snapshot")
				snapBtn.SetVAlign(gtk.AlignCenter)
				snapBtn.ConnectClicked(func() {
					snapBtn.SetSensitive(false)
					dv.takeSQLiteSnapshot(dbItem.ProjectName, dbItem.Path)
				})
				row.AddSuffix(snapBtn)
				activeGroup.Add(row)
			}
		}

		if mariaRunning {
			if mariaDBs, err := dv.supervisor.ListMariaDBDatabases(); err == nil {
				for _, dbName := range mariaDBs {
					hasAnyDB = true
					schemaName := dbName
					row := adw.NewActionRow()
					row.SetTitle(schemaName)
					row.SetSubtitle(fmt.Sprintf("MariaDB • 127.0.0.1:%d", dv.cfg.MariaDBPort))

					snapBtn := gtk.NewButtonWithLabel("Snapshot")
					snapBtn.SetVAlign(gtk.AlignCenter)
					snapBtn.ConnectClicked(func() {
						snapBtn.SetSensitive(false)
						dv.takeMariaDBSnapshot(schemaName, schemaName)
					})
					row.AddSuffix(snapBtn)
					activeGroup.Add(row)
				}
			}
		}
	}

	if !hasAnyDB {
		emptyDBRow := adw.NewActionRow()
		emptyDBRow.SetTitle("No Project Databases Detected")
		emptyDBRow.SetSubtitle("Create a project SQLite file or start MariaDB to manage schemas.")
		activeGroup.Add(emptyDBRow)
	}

	prefPage.Add(activeGroup)

	// 3. Database Time-Machine Snapshots
	snapGroup := adw.NewPreferencesGroup()
	snapGroup.SetTitle("Database Time-Machine")
	snapGroup.SetDescription(fmt.Sprintf("Compressed .sql.zst snapshots stored in %s", dv.cfg.Paths.SnapshotsDir))

	snapshots, err := dv.store.ListSnapshots()
	if err != nil || len(snapshots) == 0 {
		emptyRow := adw.NewActionRow()
		emptyRow.SetTitle("No Snapshots Recorded")
		emptyRow.SetSubtitle("Snapshots created before migrations will appear here for atomic restoration.")
		snapGroup.Add(emptyRow)
	} else {
		for _, s := range snapshots {
			snap := s
			row := adw.NewActionRow()
			row.SetTitle(snap.Filename)
			row.SetSubtitle(fmt.Sprintf("%s (%s) • %s • %s", snap.ProjectName, snap.DBEngine, snap.SizeLabel, snap.CreatedAt))

			restoreBtn := gtk.NewButtonWithLabel("Restore")
			restoreBtn.SetVAlign(gtk.AlignCenter)
			restoreBtn.ConnectClicked(func() {
				restoreBtn.SetSensitive(false)
				dv.restoreSnapshot(snap.ID, snap.Filename)
			})
			row.AddSuffix(restoreBtn)

			delBtn := gtk.NewButtonFromIconName("user-trash-symbolic")
			delBtn.SetTooltipText("Delete snapshot")
			delBtn.AddCSSClass("destructive-action")
			delBtn.SetVAlign(gtk.AlignCenter)
			delBtn.ConnectClicked(func() {
				dv.deleteSnapshot(snap.ID)
			})
			row.AddSuffix(delBtn)

			snapGroup.Add(row)
		}
	}

	prefPage.Add(snapGroup)
	dv.contentBox.Append(prefPage)
}

func (dv *DatabasesView) toggleMariaDB(currentlyRunning bool) {
	if dv.supervisor == nil {
		return
	}
	go func() {
		var err error
		if currentlyRunning {
			err = dv.supervisor.StopMariaDB()
		} else {
			err = dv.supervisor.StartMariaDB()
		}

		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("MariaDB error: %v", err))
				return
			}
			if currentlyRunning {
				dv.notifyToast("Isolated MariaDB server stopped")
			} else {
				dv.notifyToast(fmt.Sprintf("Isolated MariaDB server running on 127.0.0.1:%d", dv.cfg.MariaDBPort))
			}
		})
	}()
}

func (dv *DatabasesView) toggleValkey(currentlyRunning bool) {
	if dv.valkeySup == nil {
		return
	}
	go func() {
		var err error
		if currentlyRunning {
			err = dv.valkeySup.Stop()
		} else {
			err = dv.valkeySup.Start()
		}

		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("Valkey error: %v", err))
				return
			}
			if currentlyRunning {
				dv.notifyToast("Isolated Valkey server stopped")
			} else {
				dv.notifyToast(fmt.Sprintf("Isolated Valkey server running on 127.0.0.1:%d", dv.valkeySup.Port()))
			}
		})
	}()
}

func (dv *DatabasesView) flushValkey() {
	if dv.valkeySup == nil {
		return
	}
	go func() {
		err := dv.valkeySup.FlushAll()
		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("Flush failed: %v", err))
				return
			}
			dv.notifyToast("Valkey cache cleared (FLUSHALL)")
		})
	}()
}

func (dv *DatabasesView) takeSQLiteSnapshot(projectName, sqlitePath string) {
	if dv.timeMachine == nil {
		return
	}
	go func() {
		snap, err := dv.timeMachine.CreateSQLiteSnapshot(projectName, sqlitePath)
		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("Snapshot failed: %v", err))
				return
			}
			dv.notifyToast(fmt.Sprintf("Saved snapshot %s (%s)", snap.Filename, snap.SizeLabel))
		})
	}()
}

func (dv *DatabasesView) takeMariaDBSnapshot(projectName, dbName string) {
	if dv.timeMachine == nil {
		return
	}
	go func() {
		snap, err := dv.timeMachine.CreateMariaDBSnapshot(projectName, dbName)
		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("Snapshot failed: %v", err))
				return
			}
			dv.notifyToast(fmt.Sprintf("Saved snapshot %s (%s)", snap.Filename, snap.SizeLabel))
		})
	}()
}

func (dv *DatabasesView) restoreSnapshot(snapshotID int64, filename string) {
	if dv.timeMachine == nil {
		return
	}
	go func() {
		err := dv.timeMachine.RestoreSnapshot(snapshotID)
		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("Restore failed: %v", err))
				return
			}
			dv.notifyToast(fmt.Sprintf("Restored %s atomically", filename))
		})
	}()
}

func (dv *DatabasesView) deleteSnapshot(snapshotID int64) {
	if dv.timeMachine == nil {
		return
	}
	go func() {
		err := dv.timeMachine.DeleteSnapshot(snapshotID)
		glib.IdleAdd(func() {
			dv.Refresh()
			if err != nil {
				dv.notifyToast(fmt.Sprintf("Delete failed: %v", err))
				return
			}
			dv.notifyToast("Snapshot deleted")
		})
	}()
}

func (dv *DatabasesView) openCreateSQLiteDialog() {
	projects, err := dv.store.ListProjects()
	if err != nil || len(projects) == 0 {
		dv.notifyToast("Create a project in Projects first before adding a SQLite database")
		return
	}

	var projectNames []string
	for _, p := range projects {
		if p.Name != "sentra-db" {
			projectNames = append(projectNames, p.Name)
		}
	}
	if len(projectNames) == 0 {
		dv.notifyToast("Create a project in Projects first before adding a SQLite database")
		return
	}

	dialog := gtk.NewWindow()
	dialog.SetTitle("New Project SQLite Database")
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

	projLabel := gtk.NewLabel("Target Project")
	projLabel.SetXAlign(0)
	projDropdown := gtk.NewDropDownFromStrings(projectNames)
	projDropdown.SetSelected(0)

	fileLabel := gtk.NewLabel("SQLite Filename")
	fileLabel.SetXAlign(0)
	fileEntry := gtk.NewEntry()
	fileEntry.SetText("database.sqlite")

	body.Append(projLabel)
	body.Append(projDropdown)
	body.Append(fileLabel)
	body.Append(fileEntry)

	toolbar.SetContent(body)
	dialog.SetChild(toolbar)

	createBtn.ConnectClicked(func() {
		if dv.supervisor == nil {
			dialog.Close()
			return
		}
		selectedProj := projectNames[projDropdown.Selected()]
		path, createErr := dv.supervisor.CreateProjectSQLiteDB(selectedProj, fileEntry.Text())
		if createErr != nil {
			dv.notifyToast(createErr.Error())
			return
		}
		dialog.Close()
		dv.Refresh()
		dv.notifyToast(fmt.Sprintf("Created %s", path))
	})

	dialog.Present()
}

func (dv *DatabasesView) openCreateMariaDBDialog() {
	dialog := gtk.NewWindow()
	dialog.SetTitle("New MariaDB Database")
	dialog.SetModal(true)
	dialog.SetDefaultSize(400, 190)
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

	nameLabel := gtk.NewLabel("Database Name (letters, numbers, underscores)")
	nameLabel.SetXAlign(0)
	nameEntry := gtk.NewEntry()
	nameEntry.SetPlaceholderText("e.g. demo_app")

	body.Append(nameLabel)
	body.Append(nameEntry)

	toolbar.SetContent(body)
	dialog.SetChild(toolbar)

	createBtn.ConnectClicked(func() {
		if dv.supervisor == nil {
			dialog.Close()
			return
		}
		dbName := strings.TrimSpace(nameEntry.Text())
		if err := dv.supervisor.CreateMariaDBDatabase(dbName); err != nil {
			dv.notifyToast(err.Error())
			return
		}
		dialog.Close()
		dv.Refresh()
		dv.notifyToast(fmt.Sprintf("Created MariaDB database %s", dbName))
	})

	dialog.Present()
}