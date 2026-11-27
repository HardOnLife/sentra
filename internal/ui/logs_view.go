package ui

import (
	"fmt"

	"sentra/internal/config"
	"sentra/internal/logs"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// LogsView displays live PHP-FPM, MariaDB, and Valkey log output.
type LogsView struct {
	root        *adw.ToolbarView
	pathLabel   *gtk.Label
	textView    *gtk.TextView
	cfg         *config.Config
	inspector   *logs.Inspector
	notifyToast func(string)
	activeChan  string
}

// NewLogsView builds the interactive runtime Logs view.
func NewLogsView(cfg *config.Config, inspector *logs.Inspector, notify func(string)) *LogsView {
	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()

	sourceDrop := gtk.NewDropDownFromStrings([]string{"PHP-FPM Log", "MariaDB Log", "Valkey / Redis Log"})
	sourceDrop.SetSelected(0)
	header.PackStart(sourceDrop)

	clearBtn := gtk.NewButtonFromIconName("user-trash-symbolic")
	clearBtn.SetTooltipText("Clear current log file")
	header.PackEnd(clearBtn)

	refreshBtn := gtk.NewButtonFromIconName("view-refresh-symbolic")
	refreshBtn.SetTooltipText("Reload log tail")
	header.PackEnd(refreshBtn)

	toolbar.AddTopBar(header)

	body := gtk.NewBox(gtk.OrientationVertical, 8)
	body.AddCSSClass("view-container")
	body.SetVExpand(true)
	body.SetHExpand(true)

	pathLabel := gtk.NewLabel("")
	pathLabel.SetXAlign(0)
	pathLabel.AddCSSClass("dim-label")
	pathLabel.AddCSSClass("caption")
	body.Append(pathLabel)

	scroll := gtk.NewScrolledWindow()
	scroll.SetPolicy(gtk.PolicyAutomatic, gtk.PolicyAutomatic)
	scroll.SetVExpand(true)
	scroll.SetHExpand(true)

	textView := gtk.NewTextView()
	textView.SetEditable(false)
	textView.SetCursorVisible(false)
	textView.SetWrapMode(gtk.WrapWordChar)
	textView.AddCSSClass("monospace")
	textView.SetTopMargin(10)
	textView.SetBottomMargin(10)
	textView.SetLeftMargin(10)
	textView.SetRightMargin(10)
	scroll.SetChild(textView)

	body.Append(scroll)
	toolbar.SetContent(body)

	lv := &LogsView{
		root:        toolbar,
		pathLabel:   pathLabel,
		textView:    textView,
		cfg:         cfg,
		inspector:   inspector,
		notifyToast: notify,
		activeChan:  "php",
	}

	sourceDrop.Connect("notify::selected", func() {
		switch sourceDrop.Selected() {
		case 1:
			lv.activeChan = "mariadb"
		case 2:
			lv.activeChan = "valkey"
		default:
			lv.activeChan = "php"
		}
		lv.Refresh()
	})

	refreshBtn.ConnectClicked(func() {
		lv.Refresh()
	})

	clearBtn.ConnectClicked(func() {
		if lv.inspector == nil {
			return
		}
		if err := lv.inspector.ClearLog(lv.activeChan); err != nil {
			lv.notifyToast(fmt.Sprintf("Failed to clear log: %v", err))
			return
		}
		lv.Refresh()
		lv.notifyToast("Log file cleared")
	})

	lv.Refresh()
	return lv
}

// Widget returns the root widget for embedding in the main stack.
func (lv *LogsView) Widget() gtk.Widgetter {
	return lv.root
}

// Refresh reloads the latest lines from the active service log file.
func (lv *LogsView) Refresh() {
	if lv.inspector == nil {
		return
	}
	path, content, err := lv.inspector.ReadLog(lv.activeChan, 250)
	lv.pathLabel.SetText(path)
	if err != nil {
		lv.textView.Buffer().SetText(err.Error())
		return
	}
	lv.textView.Buffer().SetText(content)
}