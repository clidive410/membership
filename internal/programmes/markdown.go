package programmes

import (
	"bytes"
	"html/template"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer/html"
)

// markdown renders the programme texts (introduction, notes for members,
// event details). They are written by the Diving Officer in Markdown:
// **bold**, *italic*, [a link](https://example.org), lists, and a web
// address on its own becomes a link. A single line break is kept, because
// the texts are typed as plain paragraphs.
//
// HTML typed into the text is not passed through (goldmark omits it unless
// told otherwise) and links with a dangerous scheme lose their address, so
// the output is safe to put in a page as it is.
var markdown = goldmark.New(
	goldmark.WithExtensions(extension.Linkify),
	goldmark.WithRendererOptions(html.WithHardWraps()),
)

// What goldmark leaves in place of HTML it did not pass through.
var omittedHTML = regexp.MustCompile(`<!-- raw HTML omitted -->\n?`)

// An image: the texts have no use for one, and it would make every reader's
// browser fetch whatever address the author typed.
var imageTag = regexp.MustCompile(`<img [^>]*alt="([^"]*)"[^>]*>`)

// RenderMarkdown returns the HTML of a text written in Markdown, "" for an
// empty text. Raw HTML in the text is dropped and images are replaced by
// their description.
func RenderMarkdown(src string) template.HTML {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	var buf bytes.Buffer
	if err := markdown.Convert([]byte(src), &buf); err != nil {
		// Never seen with an in-memory writer; fall back to the escaped text.
		return template.HTML("<p>" + template.HTMLEscapeString(src) + "</p>") // #nosec G203 -- escaped above
	}
	out := omittedHTML.ReplaceAllString(buf.String(), "")
	out = imageTag.ReplaceAllString(out, "$1")
	return template.HTML(strings.TrimSpace(out)) // #nosec G203 -- goldmark output without raw HTML
}
