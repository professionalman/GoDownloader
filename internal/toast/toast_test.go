package toast

import "testing"

func TestDocument(t *testing.T) {
	for _, tc := range []struct {
		toast Toast
		want  string
	}{
		{Toast{Title: "Download finished", Text: "a.zip"},
			`<toast launch="open"><visual><binding template="ToastGeneric"><text>Download finished</text><text>a.zip</text></binding></visual></toast>`},
		{Toast{Title: "T", Text: "<b> & \"c\"\x01\n\xff😀", Button: "Show in folder"},
			`<toast launch="open"><visual><binding template="ToastGeneric"><text>T</text><text>&lt;b&gt; &amp; &#34;c&#34;&#xA;&#x1F600;</text></binding></visual>` +
				`<actions><action content="Show in folder" arguments="button"></action></actions></toast>`},
	} {
		if got, err := tc.toast.document(); err != nil || got != tc.want {
			t.Errorf("%v\n got %s\nwant %s", err, got, tc.want)
		}
	}
}
