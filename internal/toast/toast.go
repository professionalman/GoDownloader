// Package toast shows notifications of Windows, which also stay in its notification centre.
package toast

import (
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
)

// Toast is one notification.
type Toast struct {
	Title string
	Text  string
	// Button is the text of a button below the text. Without it there is none.
	Button string
	// Clicked is called after a click on the notification, or on its button. Only while the program runs.
	Clicked func(button bool)
}

// App is what Windows shows as the sender.
type App struct {
	// ID is known to Windows only. It must stay the same, because the user's choices in the Windows settings belong to it.
	ID   string
	Name string
	Icon string // the path of a picture
}

// ErrSwitchedOff means that the user does not want notifications, of this program or of any.
var ErrSwitchedOff = errors.New("notifications are switched off in Windows")

const buttonArgument = "button"

// document is the notification in the form that Windows wants.
func (t Toast) document() (string, error) {
	type action struct {
		Content   string `xml:"content,attr"`
		Arguments string `xml:"arguments,attr"`
	}
	doc := struct {
		XMLName xml.Name `xml:"toast"`
		Launch  string   `xml:"launch,attr"`
		Visual  struct {
			Binding struct {
				Template string   `xml:"template,attr"`
				Text     []string `xml:"text"`
			} `xml:"binding"`
		} `xml:"visual"`
		Actions *struct {
			Action action `xml:"action"`
		} `xml:"actions"`
	}{Launch: "open"}
	doc.Visual.Binding.Template = "ToastGeneric"
	doc.Visual.Binding.Text = []string{clean(t.Title), clean(t.Text)}
	if t.Button != "" {
		doc.Actions = &struct {
			Action action `xml:"action"`
		}{action{Content: clean(t.Button), Arguments: buttonArgument}}
	}
	raw, err := xml.Marshal(doc)
	return numbered(string(raw)), err
}

// numbered writes characters such as an emoji as numbers. ole.NewHString counts each of them as one, but for Windows they are
// two, so the end of the text would be missing.
func numbered(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r > 0xFFFF {
			fmt.Fprintf(&b, "&#x%X;", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// clean leaves out what XML does not allow: file names can contain it.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\n' || r == 0xFFFE || r == 0xFFFF {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}
