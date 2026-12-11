package programmes

import (
	"strconv"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// PlainText returns a programme text (see markdown) without its Markdown
// markup, for output that has no rich text, such as the PDF: emphasis loses
// its markers, a link becomes "text (address)", a list item starts with a
// bullet or its number, and paragraphs are separated by an empty line. HTML
// typed into the text is dropped, as in RenderMarkdown.
func PlainText(src string) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	source := []byte(src)
	doc := markdown.Parser().Parse(text.NewReader(source))
	var blocks []string
	plainBlocks(doc, source, "", &blocks)
	return strings.Join(blocks, "\n\n")
}

// plainBlocks appends the text of n's block children, each line of a block
// after its first indented by indent.
func plainBlocks(n ast.Node, source []byte, indent string, out *[]string) {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch b := c.(type) {
		case *ast.List:
			var items []string
			number := b.Start
			for li := b.FirstChild(); li != nil; li = li.NextSibling() {
				marker := "• "
				if b.IsOrdered() {
					marker = strconv.Itoa(number) + ". "
					number++
				}
				var inner []string
				plainBlocks(li, source, indent+strings.Repeat(" ", len([]rune(marker))), &inner)
				items = append(items, indent+marker+strings.TrimLeft(strings.Join(inner, "\n"), " "))
			}
			*out = append(*out, strings.Join(items, "\n"))
		case *ast.Blockquote:
			plainBlocks(b, source, indent, out)
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			var sb strings.Builder
			for i := 0; i < c.Lines().Len(); i++ {
				seg := c.Lines().At(i)
				sb.WriteString(indent)
				sb.Write(seg.Value(source))
			}
			*out = append(*out, strings.TrimRight(sb.String(), "\n"))
		case *ast.HTMLBlock, *ast.ThematicBreak:
			// nothing to say
		default:
			var sb strings.Builder
			plainInline(c, source, &sb)
			if s := strings.TrimSpace(sb.String()); s != "" {
				*out = append(*out, indent+strings.ReplaceAll(s, "\n", "\n"+indent))
			}
		}
	}
}

// plainInline writes the text of n's inline children.
func plainInline(n ast.Node, source []byte, sb *strings.Builder) {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		switch in := c.(type) {
		case *ast.Text:
			sb.Write(in.Segment.Value(source))
			if in.SoftLineBreak() || in.HardLineBreak() {
				sb.WriteByte('\n')
			}
		case *ast.String:
			sb.Write(in.Value)
		case *ast.AutoLink:
			sb.Write(in.Label(source))
		case *ast.Link:
			var label strings.Builder
			plainInline(in, source, &label)
			sb.WriteString(label.String())
			dest := strings.TrimPrefix(string(in.Destination), "mailto:")
			if dest != "" && dest != label.String() {
				sb.WriteString(" (" + dest + ")")
			}
		case *ast.RawHTML:
			// dropped, as in RenderMarkdown
		default: // emphasis, code spans, images (their description)
			plainInline(c, source, sb)
		}
	}
}
