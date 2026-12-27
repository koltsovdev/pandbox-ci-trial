package telegram

import (
	"cmp"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	tableast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	richHTMLLimit     = 32768
	richBlockLimit    = 500
	richDepthLimit    = 16
	richColumnLimit   = 20
	richChromeBlocks  = 3    // Optional author, footer and recovery notice.
	richChromeBytes   = 4096 // Markup, escaped labels and an optional timestamp.
	thinkingTextLimit = 4000
	maxMarkdownBytes  = 64 << 10
)

type agentTextBody struct {
	rich     string
	plain    string
	entities []agentTextEntity
	width    int
	blocks   int
}

func (b agentTextBody) append(next agentTextBody) agentTextBody {
	if b.width == 0 {
		return next
	}
	if next.width == 0 {
		return b
	}
	const separator = "\n\n"
	entities := make([]agentTextEntity, 0, len(b.entities)+len(next.entities))
	entities = append(entities, b.entities...)
	return agentTextBody{
		rich: b.rich + next.rich, plain: b.plain + separator + next.plain,
		entities: appendShiftedEntities(entities, next.entities, b.width+len(separator)),
		width:    b.width + len(separator) + next.width, blocks: b.blocks + next.blocks,
	}
}

func (b agentTextBody) fits(width int) bool {
	return b.width <= width && b.blocks <= richBlockLimit-richChromeBlocks && len(b.rich) <= richHTMLLimit-richChromeBytes
}

// agentTextRender is the full replaceable body, including any trusted author and
// activity footer. Both formats derive from the same Markdown parse.
type agentTextRender struct {
	possibleDuplicate bool
	rich              string
	plain             string
	entities          []agentTextEntity
}

const (
	possibleDuplicateNotice = "Possible duplicate"
	possibleDuplicatePrefix = possibleDuplicateNotice + "\n\n"
	deliveryTextLimit       = textLimit - len(possibleDuplicatePrefix)
)

func (content agentTextRender) markPossibleDuplicate() agentTextRender {
	content.possibleDuplicate = true
	content.rich = "<p>" + possibleDuplicateNotice + "</p>" + content.rich
	content.plain = possibleDuplicatePrefix + content.plain
	content.entities = shiftDuplicateEntities(content.entities)
	return content
}

func shiftDuplicateEntities(entities []agentTextEntity) []agentTextEntity {
	shifted := slices.Clone(entities)
	for i := range shifted {
		shifted[i].Offset += len(possibleDuplicatePrefix)
	}
	return shifted
}

type agentTextEntity struct {
	Type     string `json:"type"`
	Offset   int    `json:"offset"`
	Length   int    `json:"length"`
	URL      string `json:"url,omitempty"`
	Language string `json:"language,omitempty"`
}

func appendShiftedEntities(dst, src []agentTextEntity, offset int) []agentTextEntity {
	for _, entity := range src {
		entity.Offset += offset
		dst = append(dst, entity)
	}
	return dst
}

func composeAgentText(body agentTextBody, author string, footer agentTextBody, startedAt time.Time) agentTextRender {
	rich := body.rich
	plain := body.plain
	entities := append([]agentTextEntity(nil), body.entities...)
	if author = cardPlainText.Replace(strings.TrimSpace(author)); author != "" {
		prefix := author + "\n\n"
		shift := textWidth(prefix)
		for i := range entities {
			entities[i].Offset += shift
		}
		entities = append([]agentTextEntity{{Type: "bold", Length: textWidth(author)}}, entities...)
		rich = "<p><b>" + html.EscapeString(author) + "</b></p>" + rich
		plain = prefix + plain
	}
	if footer.width != 0 {
		richFooter, plainFooter := footer.rich, footer.plain
		if !startedAt.IsZero() {
			richFooter += fmt.Sprintf(" · <tg-time unix=\"%d\" format=\"r\">started</tg-time>", startedAt.Unix())
			// Keep the fallback readable on servers without relative date entities.
			plainFooter += " · started " + startedAt.UTC().Format("15:04 UTC")
		}
		rich += "<p>" + richFooter + "</p>"
		plain += "\n\n"
		entities = appendShiftedEntities(entities, footer.entities, textWidth(plain))
		plain += plainFooter
	}
	return agentTextRender{rich: rich, plain: plain, entities: entities}
}

func richTextWithBreaks(value string) string {
	return strings.ReplaceAll(html.EscapeString(value), "\n", "<br>")
}

func (r *agentBlockRenderer) writeBold(value string) {
	start := r.width
	r.open("b")
	r.writeText(value)
	r.close("b")
	r.addStyle("bold", "", start, r.width)
}

func plainAgentText(value string) agentTextBody {
	return plainAgentBody(cardPlainText.Replace(value))
}

// titleAgentText is a card title: one bold line in both payload forms.
func titleAgentText(value string) agentTextBody {
	return titledAgentBody(cardPlainText.Replace(value), "")
}

// titledAgentBody is a plain paragraph whose leading title is bold. Both
// parts are already plain card text.
func titledAgentBody(title, rest string) agentTextBody {
	body := plainAgentBody(title + rest)
	if body.width == 0 || strings.TrimSpace(title) == "" {
		return body
	}
	body.rich = "<p><b>" + richTextWithBreaks(title) + "</b>" + richTextWithBreaks(rest) + "</p>"
	body.entities = []agentTextEntity{{Type: "bold", Length: textWidth(title)}}
	return body
}

func plainAgentBody(value string) agentTextBody {
	if strings.TrimSpace(value) == "" {
		return agentTextBody{}
	}
	return agentTextBody{rich: "<p>" + richTextWithBreaks(value) + "</p>", plain: value, width: textWidth(value), blocks: 1}
}

var agentMarkdown = goldmark.New(goldmark.WithExtensions(extension.Table))

func renderAgentText(source string, limit, reservedWidth int) []agentTextBody {
	return renderAgentTextWithBlockReserve(source, limit, reservedWidth, 0)
}

func renderAgentTextWithBlockReserve(source string, limit, reservedWidth, reservedBlocks int) []agentTextBody {
	width := min(limit, textLimit) - reservedWidth
	if width < 2 || strings.TrimSpace(source) == "" {
		return nil
	}
	if len(source) > maxMarkdownBytes {
		return splitPlainAgentBody(cardPlainText.Replace(source), width)
	}
	fits := func(body agentTextBody) bool {
		return body.fits(width) && body.blocks+reservedBlocks <= richBlockLimit-richChromeBlocks
	}
	input := []byte(source)
	doc := agentMarkdown.Parser().Parse(text.NewReader(input))
	var parts []agentTextBody
	var current agentTextBody
	pack := func(block agentTextBody) {
		if block.width == 0 {
			return
		}
		combined := current.append(block)
		if fits(combined) {
			current = combined
		} else {
			if current.width != 0 {
				parts = append(parts, current)
			}
			current = block
		}
	}
	for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
		r := agentBlockRenderer{source: input}
		r.render(node, 1)
		block := r.body()
		if !r.overLimit && fits(block) {
			pack(block)
			continue
		}
		// A single oversized block cannot always be divided at a Markdown
		// boundary. Preserve its text and reopen fenced code for each part.
		if node.Kind() != ast.KindCodeBlock && node.Kind() != ast.KindFencedCodeBlock {
			for _, part := range splitPlainAgentBody(plainWithLinkTargets(block), width) {
				pack(part)
			}
			continue
		}
		for _, part := range splitText(block.plain, width) {
			r := agentBlockRenderer{}
			r.code(part, block.entities[0].Language, "pre", true)
			pack(r.body())
		}
	}
	if current.width != 0 {
		parts = append(parts, current)
	}
	return parts
}

func splitPlainAgentBody(plain string, widthLimit int) []agentTextBody {
	var parts []agentTextBody
	var start, width, boundary, boundaryWidth int
	add := func(end int) {
		if body := plainAgentBody(plain[start:end]); body.width > 0 {
			parts = append(parts, body)
		}
	}
	for index, r := range plain {
		size := runeTextWidth(r)
		// The mention guard is part of the preceding @ and must stay with it.
		guarded := r == '@' && strings.HasPrefix(plain[index+1:], "\u200b")
		cost := size
		if guarded {
			cost++
		}
		if width+cost > widthLimit {
			if boundary > start && width-boundaryWidth+cost <= widthLimit {
				add(boundary)
				start, width = boundary, width-boundaryWidth
			} else {
				add(index)
				start, width = index, 0
			}
		}
		width += size
		if r == ' ' || r == '\n' || r == '\t' {
			boundary, boundaryWidth = index+1, width
		}
	}
	add(len(plain))
	return parts
}

func plainWithLinkTargets(block agentTextBody) string {
	type target struct {
		end int
		url string
	}
	var links []target
	for _, entity := range block.entities {
		if entity.Type == "text_link" && entity.URL != "" {
			links = append(links, target{entity.Offset + entity.Length, entity.URL})
		}
	}
	if len(links) == 0 {
		return block.plain
	}
	slices.SortStableFunc(links, func(a, b target) int { return cmp.Compare(a.end, b.end) })
	var plain strings.Builder
	var from, offset int
	for index, r := range block.plain {
		for len(links) != 0 && links[0].end == offset {
			plain.WriteString(block.plain[from:index])
			plain.WriteString(" (" + links[0].url + ")")
			from, links = index, links[1:]
		}
		offset += runeTextWidth(r)
	}
	plain.WriteString(block.plain[from:])
	for _, link := range links {
		plain.WriteString(" (" + link.url + ")")
	}
	return plain.String()
}

func runeTextWidth(r rune) int {
	if r > 0xffff {
		return 2
	}
	return 1
}

type agentBlockRenderer struct {
	source    []byte
	rich      strings.Builder
	plain     strings.Builder
	entities  []agentTextEntity
	width     int
	blocks    int
	overLimit bool
}

func (r *agentBlockRenderer) body() agentTextBody {
	if strings.TrimSpace(r.plain.String()) == "" {
		return agentTextBody{}
	}
	return agentTextBody{
		rich: r.rich.String(), plain: r.plain.String(), entities: r.entities,
		width: r.width, blocks: r.blocks,
	}
}

func (r *agentBlockRenderer) writePlain(value string) {
	r.plain.WriteString(value)
	r.width += textWidth(value)
}

func (r *agentBlockRenderer) writeText(value string) {
	value = cardPlainText.Replace(value)
	r.writePlain(value)
	r.rich.WriteString(richTextWithBreaks(value))
}

func (r *agentBlockRenderer) open(tag string) {
	r.rich.WriteString("<" + tag + ">")
}

func (r *agentBlockRenderer) close(tag string) {
	r.rich.WriteString("</" + tag + ">")
}

func (r *agentBlockRenderer) children(node ast.Node, depth int, separator string) {
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		before := r.width
		r.render(child, depth+1)
		if (r.width > before || node.Kind() == tableast.KindTableRow || node.Kind() == tableast.KindTableHeader) &&
			child.NextSibling() != nil {
			r.writePlain(separator)
		}
	}
}

func (r *agentBlockRenderer) render(node ast.Node, depth int) {
	if depth > richDepthLimit {
		r.overLimit = true
		r.deepText(node)
		return
	}
	switch n := node.(type) {
	case *ast.Text:
		r.writeText(markdownText(n, r.source))
	case *ast.String:
		r.writeText(string(n.Value))
	case *ast.Paragraph:
		r.blocks++
		r.open("p")
		r.children(n, depth, "")
		r.close("p")
	case *ast.TextBlock:
		r.children(n, depth, "")
	case *ast.Heading:
		r.blocks++
		r.styled(n, depth, "h"+strconv.Itoa(n.Level), "bold", "")
	case *ast.Emphasis:
		if n.Level == 2 {
			r.styled(n, depth, "b", "bold", "")
		} else {
			r.styled(n, depth, "i", "italic", "")
		}
	case *ast.CodeSpan:
		r.code(codeSpan(n, r.source), "", "code", false)
	case *ast.CodeBlock:
		r.overLimit = r.overLimit || depth >= richDepthLimit
		r.code(string(n.Lines().Value(r.source)), "", "pre", true)
	case *ast.FencedCodeBlock:
		r.overLimit = r.overLimit || depth >= richDepthLimit
		r.code(string(n.Lines().Value(r.source)), string(n.Language(r.source)), "pre", true)
	case *ast.List:
		r.list(n, depth)
	case *ast.Blockquote:
		r.blocks++
		r.open("blockquote")
		r.writePlain("› ")
		r.children(n, depth, "\n\n› ")
		r.close("blockquote")
	case *tableast.Table:
		r.blocks++
		if len(n.Alignments) > richColumnLimit {
			r.overLimit = true
		}
		r.open("table")
		r.children(n, depth, "\n")
		r.close("table")
	case *tableast.TableHeader, *tableast.TableRow:
		r.blocks++
		r.open("tr")
		r.children(n, depth, " | ")
		r.close("tr")
	case *tableast.TableCell:
		tag := "td"
		if n.Parent().Kind() == tableast.KindTableHeader {
			tag = "th"
		}
		r.open(tag)
		r.children(n, depth, "")
		r.close(tag)
	case *ast.Link:
		r.styled(n, depth, "a", "text_link", safeAgentURL(n.Destination))
	case *ast.AutoLink:
		if destination := safeAgentURL(n.URL(r.source)); destination != "" {
			r.linkStart(destination)
			start := r.width
			r.writeText(string(n.Label(r.source)))
			r.style("text_link", destination, start, len(r.entities))
			r.close("a")
		} else {
			r.writeText(string(n.Label(r.source)))
		}
	case *ast.Image:
		// Keep the label but never the image URL or a media block.
		r.children(n, depth, "")
	case *ast.RawHTML:
		r.writeText(string(n.Segments.Value(r.source)))
	case *ast.HTMLBlock:
		r.blocks++
		r.open("p")
		r.writeText(rawHTMLBlock(n, r.source))
		r.close("p")
	case *ast.ThematicBreak:
		r.blocks++
		r.rich.WriteString("<hr/>")
		r.writePlain("───")
	}
}

func rawHTMLBlock(node *ast.HTMLBlock, source []byte) string {
	raw := string(node.Lines().Value(source))
	if node.HasClosure() {
		raw += string(node.ClosureLine.Value(source))
	}
	return strings.TrimSuffix(raw, "\n")
}

func markdownText(node *ast.Text, source []byte) string {
	value := node.Value(source)
	if !node.IsRaw() {
		value = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(value)))
	}
	switch {
	case node.HardLineBreak(), node.SoftLineBreak():
		return string(value) + "\n"
	default:
		return string(value)
	}
}

func codeSpan(node *ast.CodeSpan, source []byte) string {
	var value strings.Builder
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		part := string(child.(*ast.Text).Value(source))
		value.WriteString(strings.ReplaceAll(part, "\n", " "))
	}
	return value.String()
}

// The rich formatter stops at the nesting limit. Traverse any deeper
// descendants without recursion, retaining their text in the plain fallback.
func (r *agentBlockRenderer) deepText(root ast.Node) {
	for node := root; ; {
		switch n := node.(type) {
		case *ast.Text:
			r.writePlain(markdownText(n, r.source))
		case *ast.String:
			r.writePlain(string(n.Value))
		case *ast.AutoLink:
			r.writePlain(string(n.Label(r.source)))
		case *ast.Paragraph, *ast.TextBlock, *ast.ListItem, *tableast.TableRow:
			r.writePlain("\n")
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			r.writePlain(string(n.Lines().Value(r.source)))
		case *ast.RawHTML:
			r.writePlain(string(n.Segments.Value(r.source)))
		case *ast.HTMLBlock:
			r.writePlain(rawHTMLBlock(n, r.source))
		}
		if child := node.FirstChild(); child != nil {
			node = child
			continue
		}
		for node != root && node.NextSibling() == nil {
			node = node.Parent()
		}
		if node == root {
			return
		}
		node = node.NextSibling()
	}
}

func (r *agentBlockRenderer) list(list *ast.List, depth int) {
	r.blocks++
	tag := "ul"
	if list.IsOrdered() {
		tag = "ol"
		r.rich.WriteString("<ol start=\"" + strconv.Itoa(list.Start) + "\">")
	} else {
		r.open(tag)
	}
	number := list.Start
	for item := list.FirstChild(); item != nil; item = item.NextSibling() {
		r.blocks++
		r.open("li")
		if list.IsOrdered() {
			r.writePlain(strconv.Itoa(number) + ". ")
			number++
		} else {
			r.writePlain("• ")
		}
		r.children(item, depth+1, "\n")
		r.close("li")
		if item.NextSibling() != nil {
			r.writePlain("\n")
		}
	}
	r.close(tag)
}

func safeAgentURL(raw []byte) string {
	value := string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(raw))))
	if len(value) > 2048 || strings.ContainsAny(value, "\\<>") ||
		strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return ""
	}
	target, err := url.Parse(value)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" || target.User != nil {
		return ""
	}
	return target.String()
}

func (r *agentBlockRenderer) linkStart(target string) {
	r.rich.WriteString("<a href=\"" + html.EscapeString(target) + "\">")
}

func (r *agentBlockRenderer) styled(node ast.Node, depth int, tag, kind, target string) {
	if tag == "a" {
		if target == "" {
			r.children(node, depth, "")
			return
		}
		r.linkStart(target)
	} else {
		r.open(tag)
	}
	start, firstEntity := r.width, len(r.entities)
	r.children(node, depth, "")
	r.style(kind, target, start, firstEntity)
	r.close(tag)
}

func (r *agentBlockRenderer) style(kind, target string, start, firstEntity int) {
	// Ordinary Telegram code entities cannot overlap any other formatting.
	for _, entity := range r.entities[firstEntity:] {
		if entity.Type == "code" || entity.Type == "pre" {
			r.addStyle(kind, target, start, entity.Offset)
			start = entity.Offset + entity.Length
		}
	}
	r.addStyle(kind, target, start, r.width)
}

func (r *agentBlockRenderer) addStyle(kind, target string, start, end int) {
	if end > start {
		r.entities = append(r.entities, agentTextEntity{Type: kind, Offset: start, Length: end - start, URL: target})
	}
}

var codeLanguage = regexp.MustCompile(`^[A-Za-z0-9_+-]{1,32}$`)

func (r *agentBlockRenderer) code(value, language, kind string, block bool) {
	if !codeLanguage.MatchString(language) {
		language = ""
	}
	value = strings.ReplaceAll(value, "\x00", "")
	if value == "" {
		return
	}
	if block {
		r.blocks++
		r.open("pre")
	}
	if language != "" {
		r.rich.WriteString("<code class=\"language-" + language + "\">")
	} else {
		r.open("code")
	}
	start := r.width
	r.writePlain(value)
	r.rich.WriteString(html.EscapeString(value))
	r.entities = append(r.entities, agentTextEntity{Type: kind, Offset: start, Length: r.width - start, Language: language})
	r.close("code")
	if block {
		r.close("pre")
	}
}
