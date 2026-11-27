package ui

import (
	"fmt"

	"sentra/assets"
	"sentra/internal/config"
	"sentra/internal/db"
	"sentra/internal/logs"
	"sentra/internal/mail"
	"sentra/internal/proxy"
	"sentra/internal/runtime"
	"sentra/internal/shims"
	"sentra/internal/store"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

type navItem struct {
	id       string
	title    string
	iconName string
}

// MainWindow manages the primary GNOME Libadwaita shell and navigation views.
type MainWindow struct {
	app          *adw.Application
	win          *adw.ApplicationWindow
	toastOverlay *adw.ToastOverlay
	splitView    *adw.NavigationSplitView
	contentPage  *adw.NavigationPage
	stack        *gtk.Stack
	sidebarList  *gtk.ListBox

	cfg          *config.Config
	store        *store.Store
	installer    *runtime.Installer
	supervisor   *runtime.Supervisor
	scanner      *proxy.Scanner
	certs        *proxy.CertManager
	hosts        *proxy.HostsManager
	dbSup        *db.Supervisor
	valkeySup    *db.ValkeySupervisor
	timeMachine  *db.TimeMachine
	webUI        *db.WebUIManager
	smtpServer   *mail.SMTPServer
	shimsMgr     *shims.Manager
	logInspector *logs.Inspector

	projectsView  *ProjectsView
	runtimesView  *RuntimesView
	databasesView *DatabasesView
	mailView      *MailView
	logsView      *LogsView
	settingsView  *SettingsView
}

// NewMainWindow constructs and wires the main AdwApplicationWindow.
func NewMainWindow(
	app *adw.Application,
	cfg *config.Config,
	st *store.Store,
	inst *runtime.Installer,
	sup *runtime.Supervisor,
	scanner *proxy.Scanner,
	certs *proxy.CertManager,
	hosts *proxy.HostsManager,
	dbSup *db.Supervisor,
	valkeySup *db.ValkeySupervisor,
	tm *db.TimeMachine,
	webUI *db.WebUIManager,
	smtpSrv *mail.SMTPServer,
	shimsMgr *shims.Manager,
	logInspector *logs.Inspector,
) *MainWindow {
	loadApplicationCSS()

	win := adw.NewApplicationWindow(&app.Application)
	win.SetTitle(config.AppName)
	win.SetDefaultSize(1080, 700)
	win.SetSizeRequest(760, 520)

	toastOverlay := adw.NewToastOverlay()
	win.SetContent(toastOverlay)

	mw := &MainWindow{
		app:          app,
		win:          win,
		toastOverlay: toastOverlay,
		cfg:          cfg,
		store:        st,
		installer:    inst,
		supervisor:   sup,
		scanner:      scanner,
		certs:        certs,
		hosts:        hosts,
		dbSup:        dbSup,
		valkeySup:    valkeySup,
		timeMachine:  tm,
		webUI:        webUI,
		smtpServer:   smtpSrv,
		shimsMgr:     shimsMgr,
		logInspector: logInspector,
	}

	mw.buildLayout()
	mw.bindKeyboardShortcuts()
	mw.startHealthPoller()

	if mw.smtpServer != nil {
		mw.smtpServer.SetOnReceive(func() {
			glib.IdleAdd(func() {
				if mw.mailView != nil {
					mw.mailView.Refresh()
				}
				mw.ShowToast("New local email captured")
			})
		})
	}

	return mw
}

// Show displays the main window.
func (mw *MainWindow) Show() {
	mw.win.Present()
}

// ShowToast displays a non-blocking GNOME banner toast.
func (mw *MainWindow) ShowToast(message string) {
	toast := adw.NewToast(message)
	toast.SetTimeout(3)
	mw.toastOverlay.AddToast(toast)
}

func (mw *MainWindow) buildLayout() {
	mw.splitView = adw.NewNavigationSplitView()
	mw.splitView.SetMinSidebarWidth(220)
	mw.splitView.SetMaxSidebarWidth(250)

	sidebarToolbar := adw.NewToolbarView()
	sidebarHeader := adw.NewHeaderBar()
	sidebarToolbar.AddTopBar(sidebarHeader)

	sidebarBox := gtk.NewBox(gtk.OrientationVertical, 0)
	sidebarBox.SetVExpand(true)

	mw.sidebarList = gtk.NewListBox()
	mw.sidebarList.SetSelectionMode(gtk.SelectionSingle)
	mw.sidebarList.AddCSSClass("navigation-sidebar")
	mw.sidebarList.SetVExpand(true)

	items := []navItem{
		{id: "projects", title: "Projects", iconName: "folder-symbolic"},
		{id: "runtimes", title: "Runtimes", iconName: "application-x-executable-symbolic"},
		{id: "databases", title: "Databases", iconName: "drive-harddisk-symbolic"},
		{id: "mail", title: "Mail", iconName: "mail-unread-symbolic"},
		{id: "logs", title: "Logs", iconName: "text-x-generic-symbolic"},
		{id: "settings", title: "Settings", iconName: "emblem-system-symbolic"},
	}

	var firstRow *gtk.ListBoxRow
	for idx, item := range items {
		row := buildSidebarRow(item)
		mw.sidebarList.Append(row)
		if idx == 0 {
			firstRow = row
		}
	}

	sidebarScroll := gtk.NewScrolledWindow()
	sidebarScroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	sidebarScroll.SetChild(mw.sidebarList)
	sidebarScroll.SetVExpand(true)
	sidebarBox.Append(sidebarScroll)

	footerBox := gtk.NewBox(gtk.OrientationHorizontal, 8)
	footerBox.AddCSSClass("sidebar-footer")

	versionLabel := gtk.NewLabel(fmt.Sprintf("v%s", config.AppVersion))
	versionLabel.AddCSSClass("dim-label")
	versionLabel.AddCSSClass("caption")
	versionLabel.SetHExpand(true)
	versionLabel.SetXAlign(0)

	portBadge := gtk.NewLabel(fmt.Sprintf(":%d / :%d", mw.cfg.HTTPPort, mw.cfg.HTTPSPort))
	portBadge.AddCSSClass("monospace-badge")
	portBadge.AddCSSClass("dim-label")

	footerBox.Append(versionLabel)
	footerBox.Append(portBadge)
	sidebarBox.Append(footerBox)

	sidebarToolbar.SetContent(sidebarBox)
	sidebarPage := adw.NewNavigationPage(sidebarToolbar, config.AppName)

	mw.stack = gtk.NewStack()
	mw.stack.SetTransitionType(gtk.StackTransitionTypeCrossfade)
	mw.stack.SetTransitionDuration(140)

	mw.projectsView = NewProjectsView(mw.cfg, mw.store, mw.scanner, mw.certs, mw.hosts, mw.ShowToast)
	mw.runtimesView = NewRuntimesView(mw.cfg, mw.store, mw.installer, mw.supervisor, mw.ShowToast)
	mw.databasesView = NewDatabasesView(mw.cfg, mw.store, mw.dbSup, mw.valkeySup, mw.timeMachine, mw.webUI, mw.ShowToast)
	mw.mailView = NewMailView(mw.cfg, mw.store, mw.smtpServer, mw.ShowToast)
	mw.logsView = NewLogsView(mw.cfg, mw.logInspector, mw.ShowToast)
	mw.settingsView = NewSettingsView(mw.cfg, mw.store, mw.certs, mw.hosts, mw.supervisor, mw.valkeySup, mw.shimsMgr, mw.ShowToast, func() {
		mw.app.Quit()
	})

	mw.stack.AddTitled(mw.projectsView.Widget(), "projects", "Projects")
	mw.stack.AddTitled(mw.runtimesView.Widget(), "runtimes", "Runtimes")
	mw.stack.AddTitled(mw.databasesView.Widget(), "databases", "Databases")
	mw.stack.AddTitled(mw.mailView.Widget(), "mail", "Mail")
	mw.stack.AddTitled(mw.logsView.Widget(), "logs", "Logs")
	mw.stack.AddTitled(mw.settingsView.Widget(), "settings", "Settings")

	mw.contentPage = adw.NewNavigationPage(mw.stack, "Projects")

	mw.sidebarList.ConnectRowSelected(func(row *gtk.ListBoxRow) {
		if row == nil {
			return
		}
		id := row.Name()
		mw.stack.SetVisibleChildName(id)
		for _, item := range items {
			if item.id == id {
				mw.contentPage.SetTitle(item.title)
				break
			}
		}
		mw.refreshActiveView()
	})

	if firstRow != nil {
		mw.sidebarList.SelectRow(firstRow)
	}

	mw.splitView.SetSidebar(sidebarPage)
	mw.splitView.SetContent(mw.contentPage)
	mw.toastOverlay.SetChild(mw.splitView)
}

func (mw *MainWindow) bindKeyboardShortcuts() {
	keyCtrl := gtk.NewEventControllerKey()
	keyCtrl.ConnectKeyPressed(func(keyval, _ uint, state gdk.ModifierType) bool {
		ctrl := (state & gdk.ControlMask) != 0

		if keyval == gdk.KEY_F5 || (ctrl && (keyval == gdk.KEY_r || keyval == gdk.KEY_R)) {
			mw.refreshActiveView()
			return true
		}

		if !ctrl {
			return false
		}

		switch keyval {
		case gdk.KEY_1:
			mw.selectNavIndex(0)
			return true
		case gdk.KEY_2:
			mw.selectNavIndex(1)
			return true
		case gdk.KEY_3:
			mw.selectNavIndex(2)
			return true
		case gdk.KEY_4:
			mw.selectNavIndex(3)
			return true
		case gdk.KEY_5:
			mw.selectNavIndex(4)
			return true
		case gdk.KEY_6:
			mw.selectNavIndex(5)
			return true
		case gdk.KEY_q, gdk.KEY_Q:
			mw.app.Quit()
			return true
		}
		return false
	})
	mw.win.AddController(keyCtrl)
}

func (mw *MainWindow) selectNavIndex(index int) {
	if mw.sidebarList == nil {
		return
	}
	if row := mw.sidebarList.RowAtIndex(index); row != nil {
		mw.sidebarList.SelectRow(row)
	}
}

func (mw *MainWindow) refreshActiveView() {
	if mw.stack == nil {
		return
	}
	switch mw.stack.VisibleChildName() {
	case "databases":
		if mw.dbSup != nil {
			mw.dbSup.ReconcileMariaDB()
		}
		if mw.valkeySup != nil {
			mw.valkeySup.Reconcile()
		}
		if mw.databasesView != nil {
			mw.databasesView.Refresh()
		}
	case "mail":
		if mw.mailView != nil {
			mw.mailView.Refresh()
		}
	case "logs":
		if mw.logsView != nil {
			mw.logsView.Refresh()
		}
	case "settings":
		if mw.settingsView != nil {
			mw.settingsView.Refresh()
		}
	}
}

func (mw *MainWindow) startHealthPoller() {
	glib.TimeoutSecondsAdd(15, func() bool {
		if mw.supervisor != nil {
			mw.supervisor.ReconcileWorkers()
		}
		if mw.dbSup != nil {
			mw.dbSup.ReconcileMariaDB()
		}
		if mw.valkeySup != nil {
			mw.valkeySup.Reconcile()
		}
		if mw.stack != nil {
			switch mw.stack.VisibleChildName() {
			case "databases":
				if mw.databasesView != nil {
					mw.databasesView.Refresh()
				}
			case "logs":
				if mw.logsView != nil {
					mw.logsView.Refresh()
				}
			}
		}
		return true
	})
}

func buildSidebarRow(item navItem) *gtk.ListBoxRow {
	row := gtk.NewListBoxRow()
	row.SetName(item.id)

	box := gtk.NewBox(gtk.OrientationHorizontal, 12)
	box.SetMarginTop(8)
	box.SetMarginBottom(8)
	box.SetMarginStart(8)
	box.SetMarginEnd(8)

	icon := gtk.NewImageFromIconName(item.iconName)
	label := gtk.NewLabel(item.title)
	label.SetXAlign(0)

	box.Append(icon)
	box.Append(label)
	row.SetChild(box)
	return row
}

func loadApplicationCSS() {
	provider := gtk.NewCSSProvider()
	provider.LoadFromData(assets.StyleCSS)

	if display := gdk.DisplayGetDefault(); display != nil {
		gtk.StyleContextAddProviderForDisplay(
			display,
			provider,
			gtk.STYLE_PROVIDER_PRIORITY_APPLICATION,
		)
	}
}