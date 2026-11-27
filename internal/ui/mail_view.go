package ui

import (
	"fmt"
	"strings"

	"sentra/internal/config"
	"sentra/internal/mail"
	"sentra/internal/store"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

// MailView renders a split-pane SMTP inbox, header inspector, and message body preview.
type MailView struct {
	root        *adw.ToolbarView
	contentBox  *gtk.Box
	cfg         *config.Config
	store       *store.Store
	smtpServer  *mail.SMTPServer
	notifyToast func(string)

	selectedID int64
	showRaw    bool
}

// NewMailView creates the split-pane local Mail Catcher view.
func NewMailView(
	cfg *config.Config,
	st *store.Store,
	smtp *mail.SMTPServer,
	notify func(string),
) *MailView {
	toolbar := adw.NewToolbarView()
	header := adw.NewHeaderBar()

	probeBtn := gtk.NewButtonWithLabel("Send Test Email")
	probeBtn.SetTooltipText(fmt.Sprintf("Send a test probe to 127.0.0.1:%d", cfg.SMTPPort))
	header.PackStart(probeBtn)

	clearBtn := gtk.NewButtonFromIconName("user-trash-symbolic")
	clearBtn.SetTooltipText("Clear all captured messages")
	header.PackEnd(clearBtn)

	refreshBtn := gtk.NewButtonFromIconName("view-refresh-symbolic")
	refreshBtn.SetTooltipText("Refresh inbox")
	header.PackEnd(refreshBtn)

	toolbar.AddTopBar(header)

	contentBox := gtk.NewBox(gtk.OrientationVertical, 0)
	contentBox.SetVExpand(true)
	contentBox.SetHExpand(true)
	toolbar.SetContent(contentBox)

	mv := &MailView{
		root:        toolbar,
		contentBox:  contentBox,
		cfg:         cfg,
		store:       st,
		smtpServer:  smtp,
		notifyToast: notify,
	}

	probeBtn.ConnectClicked(func() {
		if mv.smtpServer == nil {
			return
		}
		probeBtn.SetSensitive(false)
		go func() {
			err := mv.smtpServer.SendTestProbe()
			glib.IdleAdd(func() {
				probeBtn.SetSensitive(true)
				mv.Refresh()
				if err != nil {
					mv.notifyToast(fmt.Sprintf("SMTP probe failed: %v", err))
				} else {
					mv.notifyToast("Test email captured by local SMTP server")
				}
			})
		}()
	})

	refreshBtn.ConnectClicked(func() {
		mv.Refresh()
	})

	clearBtn.ConnectClicked(func() {
		if err := mv.store.ClearEmails(); err != nil {
			mv.notifyToast(fmt.Sprintf("Failed to clear inbox: %v", err))
			return
		}
		mv.selectedID = 0
		mv.Refresh()
		mv.notifyToast("SMTP inbox cleared")
	})

	mv.Refresh()
	return mv
}

// Widget returns the root widget for embedding in the main stack.
func (mv *MailView) Widget() gtk.Widgetter {
	return mv.root
}

// Refresh reloads captured SMTP messages and renders the split-pane inspector.
func (mv *MailView) Refresh() {
	for child := mv.contentBox.FirstChild(); child != nil; child = mv.contentBox.FirstChild() {
		mv.contentBox.Remove(child)
	}

	emails, err := mv.store.ListEmails()
	if err != nil {
		status := adw.NewStatusPage()
		status.SetIconName("dialog-error-symbolic")
		status.SetTitle("Failed to Load Messages")
		status.SetDescription(err.Error())
		status.SetVExpand(true)
		mv.contentBox.Append(status)
		return
	}

	if len(emails) == 0 {
		status := adw.NewStatusPage()
		status.SetIconName("mail-unread-symbolic")
		status.SetTitle("Inbox Empty")
		status.SetDescription(fmt.Sprintf(
			"Configure local applications to send SMTP traffic to 127.0.0.1:%d, or click Send Test Email.",
			mv.cfg.SMTPPort,
		))
		status.SetVExpand(true)
		mv.contentBox.Append(status)
		return
	}

	var activeMsg *store.Email
	for i := range emails {
		if emails[i].ID == mv.selectedID {
			activeMsg = &emails[i]
			break
		}
	}
	if activeMsg == nil {
		activeMsg = &emails[0]
		mv.selectedID = activeMsg.ID
	}

	if !activeMsg.IsRead {
		_ = mv.store.MarkEmailRead(activeMsg.ID)
		activeMsg.IsRead = true
	}

	paned := gtk.NewPaned(gtk.OrientationHorizontal)
	paned.SetPosition(320)
	paned.SetResizeStartChild(false)
	paned.SetShrinkStartChild(false)
	paned.SetShrinkEndChild(false)
	paned.SetVExpand(true)
	paned.SetHExpand(true)

	// Left pane: Message list
	listScroll := gtk.NewScrolledWindow()
	listScroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	listScroll.SetVExpand(true)

	listBox := gtk.NewListBox()
	listBox.SetSelectionMode(gtk.SelectionSingle)
	listBox.AddCSSClass("navigation-sidebar")

	var rowToSelect *gtk.ListBoxRow
	for i := range emails {
		msg := emails[i]
		row := gtk.NewListBoxRow()
		row.SetName(fmt.Sprintf("%d", msg.ID))

		itemBox := gtk.NewBox(gtk.OrientationVertical, 4)
		itemBox.SetMarginTop(8)
		itemBox.SetMarginBottom(8)
		itemBox.SetMarginStart(10)
		itemBox.SetMarginEnd(10)

		topLine := gtk.NewBox(gtk.OrientationHorizontal, 6)
		subjLabel := gtk.NewLabel(msg.Subject)
		subjLabel.SetXAlign(0)
		subjLabel.SetHExpand(true)
		subjLabel.SetEllipsize(3)
		if !msg.IsRead && msg.ID != activeMsg.ID {
			subjLabel.AddCSSClass("heading")
		}
		topLine.Append(subjLabel)

		if !msg.IsRead && msg.ID != activeMsg.ID {
			unreadBadge := gtk.NewLabel("New")
			unreadBadge.AddCSSClass("status-pill")
			unreadBadge.AddCSSClass("status-pill-active")
			topLine.Append(unreadBadge)
		}

		metaLabel := gtk.NewLabel(fmt.Sprintf("%s • %s", msg.Sender, msg.ReceivedAt))
		metaLabel.SetXAlign(0)
		metaLabel.SetEllipsize(3)
		metaLabel.AddCSSClass("dim-label")
		metaLabel.AddCSSClass("caption")

		itemBox.Append(topLine)
		itemBox.Append(metaLabel)
		row.SetChild(itemBox)
		listBox.Append(row)

		if msg.ID == activeMsg.ID {
			rowToSelect = row
		}
	}

	if rowToSelect != nil {
		listBox.SelectRow(rowToSelect)
	}

	listBox.ConnectRowSelected(func(row *gtk.ListBoxRow) {
		if row == nil {
			return
		}
		var clickedID int64
		_, _ = fmt.Sscanf(row.Name(), "%d", &clickedID)
		if clickedID > 0 && clickedID != mv.selectedID {
			mv.selectedID = clickedID
			mv.Refresh()
		}
	})

	listScroll.SetChild(listBox)
	paned.SetStartChild(listScroll)

	// Right pane: Header inspector & body preview
	detailBox := gtk.NewBox(gtk.OrientationVertical, 10)
	detailBox.AddCSSClass("view-container")
	detailBox.SetVExpand(true)
	detailBox.SetHExpand(true)

	headerCard := gtk.NewBox(gtk.OrientationHorizontal, 8)
	metaCol := gtk.NewBox(gtk.OrientationVertical, 4)
	metaCol.SetHExpand(true)

	titleLabel := gtk.NewLabel(activeMsg.Subject)
	titleLabel.SetXAlign(0)
	titleLabel.SetWrap(true)
	titleLabel.AddCSSClass("title-3")

	fromToLabel := gtk.NewLabel(fmt.Sprintf(
		"From: %s   •   To: %s   •   Received: %s",
		activeMsg.Sender, activeMsg.Recipient, activeMsg.ReceivedAt,
	))
	fromToLabel.SetXAlign(0)
	fromToLabel.SetWrap(true)
	fromToLabel.AddCSSClass("dim-label")

	metaCol.Append(titleLabel)
	metaCol.Append(fromToLabel)
	headerCard.Append(metaCol)

	toggleViewLabel := "View Raw Headers"
	if mv.showRaw {
		toggleViewLabel = "View Body"
	}
	modeBtn := gtk.NewButtonWithLabel(toggleViewLabel)
	modeBtn.SetVAlign(gtk.AlignStart)
	modeBtn.ConnectClicked(func() {
		mv.showRaw = !mv.showRaw
		mv.Refresh()
	})
	headerCard.Append(modeBtn)

	delMsgBtn := gtk.NewButtonFromIconName("user-trash-symbolic")
	delMsgBtn.SetTooltipText("Delete message")
	delMsgBtn.SetVAlign(gtk.AlignStart)
	delMsgBtn.ConnectClicked(func() {
		_ = mv.store.DeleteEmail(activeMsg.ID)
		mv.selectedID = 0
		mv.Refresh()
	})
	headerCard.Append(delMsgBtn)

	detailBox.Append(headerCard)

	sep := gtk.NewSeparator(gtk.OrientationHorizontal)
	detailBox.Append(sep)

	bodyScroll := gtk.NewScrolledWindow()
	bodyScroll.SetPolicy(gtk.PolicyAutomatic, gtk.PolicyAutomatic)
	bodyScroll.SetVExpand(true)
	bodyScroll.SetHExpand(true)

	textView := gtk.NewTextView()
	textView.SetEditable(false)
	textView.SetCursorVisible(false)
	textView.SetWrapMode(gtk.WrapWordChar)
	textView.SetTopMargin(10)
	textView.SetBottomMargin(10)
	textView.SetLeftMargin(10)
	textView.SetRightMargin(10)

	displayText := activeMsg.BodyText
	if mv.showRaw {
		textView.AddCSSClass("monospace")
		displayText = strings.TrimSpace(activeMsg.RawHeaders)
		if displayText == "" {
			displayText = "(No raw headers captured)"
		}
	}
	textView.Buffer().SetText(displayText)

	bodyScroll.SetChild(textView)
	detailBox.Append(bodyScroll)

	paned.SetEndChild(detailBox)
	mv.contentBox.Append(paned)
}