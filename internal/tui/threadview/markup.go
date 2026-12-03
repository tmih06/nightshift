package threadview

import (
	"html"
	"regexp"
	"slices"
	"strings"

	"charm.land/glamour/v2"
	gansi "charm.land/glamour/v2/ansi"
	gstyles "charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/compat"
	"charm.land/log/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	gmast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

// markup draws the Markdown agents write. Drawing it costs far more than the
// rest of a thread, which is drawn again on every page, so each text is drawn
// once for a width, and remembered while its session is followed. The zero value
// is ready to use.
type markup struct {
	width    int
	renderer *glamour.TermRenderer
	drawn    map[string][]string
}

// markdownStyle is glamour's stock style without its page margins, and with
// headings shown by their weight rather than their marks.
func markdownStyle() gansi.StyleConfig {
	style := gstyles.DarkStyleConfig
	if !compat.HasDarkBackground {
		style = gstyles.LightStyleConfig
	}
	margin := uint(0)
	style.Document.Margin = &margin
	style.Document.BlockPrefix, style.Document.BlockSuffix = "", ""
	style.H2.Prefix, style.H3.Prefix, style.H4.Prefix = "", "", ""
	style.H5.Prefix, style.H6.Prefix = "", ""
	return style
}

// lines is text drawn as Markdown, at most width cells wide.
func (d *markup) lines(source string, width int) []string {
	if width != d.width {
		d.width, d.renderer, d.drawn = width, nil, nil
	}
	if lines, ok := d.drawn[source]; ok {
		return lines
	}
	lines := fit(d.render(clean(source)), width)
	if d.drawn == nil {
		d.drawn = map[string][]string{}
	}
	d.drawn[source] = lines
	return lines
}

// render draws cleaned text, or leaves it as it is when it cannot be drawn.
func (d *markup) render(source string) string {
	if d.renderer == nil {
		renderer, err := glamour.NewTermRenderer(glamour.WithStyles(markdownStyle()),
			glamour.WithWordWrap(d.width), glamour.WithPreservedNewLines())
		if err != nil {
			log.Warn("cannot draw Markdown", "err", err)
			return source
		}
		d.renderer = renderer
	}
	out, err := d.renderer.Render(literal(source))
	if err != nil {
		log.Warn("cannot draw a text as Markdown", "err", err)
		return source
	}
	return onlyColors(out)
}

// fit splits drawn text into lines of at most width cells, without the padding
// and the blank lines around it that glamour adds.
func fit(drawn string, width int) []string {
	var lines []string
	for line := range strings.SplitSeq(drawn, "\n") {
		line = ansi.Truncate(line, lipgloss.Width(strings.TrimRight(ansi.Strip(line), " ")), "")
		if lipgloss.Width(line) <= width {
			lines = append(lines, line)
			continue
		}
		// A word longer than the pane, such as an address, breaks.
		lines = append(lines, strings.Split(lipgloss.Wrap(line, width, " "), "\n")...)
	}
	blank := func(line string) bool { return ansi.Strip(line) == "" }
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return lines
}

var (
	// opensBlock matches a line that, once the tags above it are escaped, could
	// open a block whose contents must be left as written.
	opensBlock = regexp.MustCompile(`^(~~~|([-+*:>]|\d{1,9}[.)])([ \t\r\n]|$))`)
	reference  = regexp.MustCompile(`&(#[xX]?[0-9a-fA-F]+|[a-zA-Z][a-zA-Z0-9]*);?`)
	colors     = regexp.MustCompile(`\x1b\[[0-9;:]*m`)
)

// literal readies a worker's Markdown for glamour, which would turn a character
// reference such as &#27; into the character it names, and would drop whatever
// looks like HTML, the type in Vec<String> included.
func literal(source string) string {
	source = reference.ReplaceAllStringFunc(source, func(written string) string {
		named := html.UnescapeString(written)
		if safe := strings.Map(printable, named); safe != named {
			return safe
		}
		return written
	})
	parser := goldmark.New(goldmark.WithExtensions(extension.GFM, extension.DefinitionList)).Parser()
	// Escaping the first line of a block of HTML shows the tags inside it, so
	// look again until none is read as HTML.
	for {
		tags := htmlTags([]byte(source), parser.Parse(text.NewReader([]byte(source))))
		if len(tags) == 0 {
			return source
		}
		for _, at := range slices.Backward(tags) {
			source = source[:at] + "&lt;" + source[at+1:]
		}
	}
}

// htmlTags is where each tag the parser reads as HTML opens, in order.
func htmlTags(source []byte, doc gmast.Node) []int {
	var tags []int
	add := func(from int) {
		if i := strings.IndexByte(string(source[from:]), '<'); i >= 0 {
			tags = append(tags, from+i)
		}
	}
	err := gmast.Walk(doc, func(n gmast.Node, entering bool) (gmast.WalkStatus, error) {
		if !entering {
			return gmast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *gmast.RawHTML:
			add(n.Segments.At(0).Start)
		case *gmast.HTMLBlock:
			for _, at := range blockTags(source, n.Lines()) {
				add(at)
			}
		}
		return gmast.WalkContinue, nil
	})
	if err != nil {
		log.Warn("cannot look for HTML in a text", "err", err)
	}
	slices.Sort(tags)
	return slices.Compact(tags)
}

// blockTags is where the lines of an HTML block start that must be escaped: the
// first, and each that could open a block once it is. Finding them all at once
// keeps a long paste of tags from being parsed again for every line. It stops
// where the next parse has to say what the lines are: at a list, a quote, or a
// fence, and after a backquote, which may open code.
func blockTags(source []byte, lines *text.Segments) []int {
	var starts []int
	for i := range lines.Len() {
		at := lines.At(i)
		line := string(source[at.Start:at.Stop])
		opening := strings.TrimLeft(line, " ")
		if i > 0 && opensBlock.MatchString(opening) {
			break
		}
		if i == 0 || (strings.HasPrefix(opening, "<") && len(line)-len(opening) < 4) {
			starts = append(starts, at.Start)
		}
		if strings.Contains(line, "`") {
			break
		}
	}
	return starts
}

// onlyColors keeps the colors of drawn text and no other escape sequence, so a
// link shows its address and never leads somewhere under other words.
func onlyColors(drawn string) string {
	var b strings.Builder
	last := 0
	keep := func(part string) {
		b.WriteString(strings.Map(printable, ansi.Strip(part)))
	}
	for _, at := range colors.FindAllStringIndex(drawn, -1) {
		keep(drawn[last:at[0]])
		b.WriteString(drawn[at[0]:at[1]])
		last = at[1]
	}
	keep(drawn[last:])
	return b.String()
}
