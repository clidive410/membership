package programmes

import (
	"strings"
	"testing"
)

func TestRenderMarkdown(t *testing.T) {
	for in, want := range map[string]string{
		"":                            "",
		"  \n ":                       "",
		"Plain text.":                 "<p>Plain text.</p>",
		"**Trip full**, waiting list": "<p><strong>Trip full</strong>, waiting list</p>",
		"*maybe*":                     "<p><em>maybe</em></p>",
		"Line one\nLine two":          "<p>Line one<br>\nLine two</p>",
		"Para one\n\nPara two":        "<p>Para one</p>\n<p>Para two</p>",
		"Read the [Booking Policy](https://www.clidive.org/policy.pdf).": `<p>Read the <a href="https://www.clidive.org/policy.pdf">Booking Policy</a>.</p>`,
		"See https://www.clidive.org/diving/ for more":                   `<p>See <a href="https://www.clidive.org/diving/">https://www.clidive.org/diving/</a> for more</p>`,
		"- kit\n- lunch": "<ul>\n<li>kit</li>\n<li>lunch</li>\n</ul>",
		"Tom & Jerry <3": "<p>Tom &amp; Jerry &lt;3</p>",
	} {
		if got := string(RenderMarkdown(in)); got != want {
			t.Errorf("RenderMarkdown(%q)\n got  %q\n want %q", in, got, want)
		}
	}
}

// Whatever is typed, the output carries no script, no event handler, no
// dangerous link and no image.
func TestRenderMarkdownIsSafe(t *testing.T) {
	for _, in := range []string{
		`<script>alert(1)</script>`,
		`hello <b onclick="alert(1)">bold</b> <img src=x onerror=alert(1)>`,
		`<a href="javascript:alert(1)">x</a>`,
		`[click](javascript:alert(1))`,
		`[click](data:text/html;base64,PHNjcmlwdD4=)`,
		`![tracker](https://evil.example/pixel.png)`,
		`<iframe src="https://evil.example"></iframe>`,
		"```\n<script>alert(1)</script>\n```",
		`<div style="position:fixed">cover</div>`,
	} {
		got := strings.ToLower(string(RenderMarkdown(in)))
		for _, bad := range []string{"<script", "onclick", "onerror", "javascript:", "data:text", "<img", "<iframe", "<div", "style="} {
			if strings.Contains(got, bad) {
				t.Errorf("RenderMarkdown(%q) contains %q: %s", in, bad, got)
			}
		}
	}
	// The HTML the first programme was typed with: the tags go, the words stay.
	got := string(RenderMarkdown(`<b>Please read the Booking Policy</b>: <b><a href="https://www.clidive.org/p.pdf">Clidive Booking Policy</a></b>`))
	if strings.Contains(got, "<b>") || strings.Contains(got, "<a ") || !strings.Contains(got, "Please read the Booking Policy") || !strings.Contains(got, "Clidive Booking Policy") {
		t.Errorf("typed HTML: %s", got)
	}
	if got := string(RenderMarkdown("![the boat](https://example.org/boat.jpg)")); got != "<p>the boat</p>" {
		t.Errorf("image: %s", got)
	}
}
