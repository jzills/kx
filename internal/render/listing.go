package render

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jzills/kx/internal/index"
	"github.com/jzills/kx/internal/kinds"
	"github.com/jzills/kx/internal/scanner"
	"github.com/jzills/kx/internal/state"
	"github.com/jzills/kx/internal/theme"
)

// AllNamespaces is how kx names a listing that spans them, wherever a single
// namespace would otherwise be shown: the caption on `kx get -A`, the sweep
// banner, an HTML page's scope, and the state views.
//
// One spelling, because these all answer the same question and a reader moving
// between them should not have to work out whether "all namespaces" and
// "All Namespaces" mean the same scope. Its wording is pinned by a test rather
// than only by the callers that print it.
const AllNamespaces = "all namespaces"

// Pod and workload phases worth coloring. Anything unlisted renders neutral
// rather than guessing, so an unfamiliar status is never miscolored as healthy.
var (
	statusGreen = map[string]bool{
		"Running": true, "Active": true, "Bound": true, "Available": true,
		"Healthy": true, "Completed": true, "Succeeded": true,
	}
	statusYellow = map[string]bool{
		"Pending": true, "Terminating": true, "Unknown": true,
	}
	statusRed = map[string]bool{
		"Error": true, "CrashLoopBackOff": true, "OOMKilled": true, "Failed": true,
		"Evicted": true, "ImagePullBackOff": true, "ErrImagePull": true,
		"InvalidImageName": true,
	}
)

// statusColor maps a STATUS cell onto a semantic style.
func statusColor(status string) string {
	switch {
	case statusGreen[status]:
		return theme.StatusOK
	case statusRed[status]:
		return theme.StatusBad
	case statusYellow[status] || strings.Contains(status, "Init") || status == "ContainerCreating":
		return theme.StatusWarn
	default:
		return theme.StatusNeutral
	}
}

// StatusStyle classifies a phase, state or reason string onto a semantic style
// name. Exported so the HTML renderer classifies identically — a second copy
// of this mapping is exactly the drift the web package exists to avoid.
func StatusStyle(status string) string { return statusColor(status) }

// kx top's usage-percentage thresholds. These mirror the diagnostic thresholds
// (_MEMORY_WARN_THRESHOLD 0.75, _MEMORY_CRITICAL_THRESHOLD 0.90,
// _CPU_WARN_THRESHOLD 0.90) re-expressed as plain percentages: a red 94% in
// kx top means what a critical finding means in kx diag. Kept in sync by hand,
// since render is a lower-level package than the commands.
const (
	memWarnPct     = 75
	memCriticalPct = 90
	cpuWarnPct     = 90 // CPU never reaches critical: throttling, not a crash.
)

// UsageStyle classifies a usage percentage for "memory" or "cpu", returning ""
// when the percentage warrants no styling.
//
// Exported for the same reason as StatusStyle, and more urgently: these
// thresholds are already kept in sync by hand with the diagnostic ones, so a
// third copy would be one copy too many.
func UsageStyle(pct int, resource string) string {
	if resource == "memory" {
		switch {
		case pct >= memCriticalPct:
			return theme.StatusBad
		case pct >= memWarnPct:
			return theme.StatusWarn
		}
		return ""
	}
	if pct >= cpuWarnPct {
		return theme.StatusWarn
	}
	return ""
}

// usagePctColor styles a "NN%" cell, returning "" to leave it unstyled.
func usagePctColor(cell, resource string) string {
	if !strings.HasSuffix(cell, "%") {
		return ""
	}
	pct, err := strconv.Atoi(strings.TrimSuffix(cell, "%"))
	if err != nil {
		return ""
	}
	return UsageStyle(pct, resource)
}

// Columns whose values read as magnitudes, so they align on the right edge.
var rightAligned = map[string]bool{"X": true, "AGE": true, "CPU%": true, "MEM%": true}

var leadingDigits = regexp.MustCompile(`^\d+`)

// alignRestarts right-aligns the numeric prefix of the RESTARTS column so the
// counts line up even when a cell carries a trailing annotation
// ("17 (3h ago)"), which plain right-alignment of the whole cell would break.
func alignRestarts(rows [][]string, col int) {
	if col < 0 {
		return
	}
	numWidth := 0
	for _, row := range rows {
		if col >= len(row) {
			continue
		}
		if match := leadingDigits.FindString(row[col]); len(match) > numWidth {
			numWidth = len(match)
		}
	}
	if numWidth == 0 {
		return
	}
	for _, row := range rows {
		if col >= len(row) {
			continue
		}
		match := leadingDigits.FindString(row[col])
		if match == "" {
			continue
		}
		row[col] = strings.Repeat(" ", numWidth-len(match)) + row[col]
	}
}

func indexOf(headers []string, name string) int {
	for i, header := range headers {
		if header == name {
			return i
		}
	}
	return -1
}

func itemLabel(count int) string {
	if count == 1 {
		return "1 item"
	}
	return strconv.Itoa(count) + " items"
}

// shownLabel is a listing's count as its caption gives it: "5 of 42 items"
// when a --limit cut it, so the rows shown are not taken for all there were.
func shownLabel(table index.Table) string {
	if table.Of > len(table.Rows) {
		return fmt.Sprintf("%d of %d items", len(table.Rows), table.Of)
	}
	return itemLabel(len(table.Rows))
}

// IndexedTable renders an indexed listing with its caption.
//
// Takes the parsed table rather than the text it would render as. The index
// service already parsed kubectl's output to number it, and re-parsing the
// padded text it produced lost anything that text cannot represent — an empty
// cell reads as column padding, so a blank the parser had recovered vanished
// again on the way here. Rows carry it intact.
func (r *Renderer) IndexedTable(table index.Table, resourceType, namespace string) {
	r.indexedTable(table, resourceType, namespace, r.width())
}

// indexedTable is IndexedTable with the available width injected, the same
// seam redrawTable takes its terminal check through: a test writes to a
// buffer, which is not a terminal, so r.width() answers pipeWidth and no
// flexing would ever be exercised.
func (r *Renderer) indexedTable(
	table index.Table, resourceType, namespace string, available int,
) {
	if table.Empty() {
		r.emptyListing(resourceType, namespace, table.Match)
		return
	}
	if !table.Indexable() {
		// Non-tabular output (JSON/YAML, or a table with no NAME column) prints
		// as-is; genuinely empty stdout (kubectl sends "No resources found" to
		// stderr) takes the empty caption above instead of silence.
		//
		// RawBlock, not Raw: this is kubectl's own document, which ends in its
		// own newline, and Raw's second one left a trailing blank line kubectl
		// never printed.
		r.RawBlock(table.Raw)
		return
	}

	if len(table.Sections) > 1 {
		r.sectionedTable(table, resourceType, namespace, available)
		return
	}

	columns, cells := styledColumnsAndCells(table.Headers, table.Rows)
	// The snapshot listing shrinks NAME exactly as the live watch does. It was
	// wired into RedrawTable alone, on the grounds that its cursor arithmetic
	// needs one physical line per row — true, and it undersold the mechanism:
	// a row wider than the terminal wraps in a static listing too, and two
	// physical lines per row is what `-o wide`, `--show-labels` and `-A` all
	// produced.
	//
	// Ellipsizing the name costs less here than it would in kubectl, which is
	// why kx can default to it: rows are addressed by number, and `kx ref 3
	// --name` prints the whole name when something else needs it.
	enableNameFlex(table.Headers, columns)

	r.Caption(kinds.PluralDisplay(resourceType), namespace, shownLabel(table))
	r.table(columns, cells, available)
}

// sectionedTable draws a listing of several kinds the way kubectl prints one:
// a table per kind under its own header, a blank line between, each sized to
// its own columns. One caption heads them all, counting every row, since the
// indexes run on from one table into the next.
func (r *Renderer) sectionedTable(
	table index.Table, resourceType, namespace string, available int,
) {
	r.Caption(kinds.PluralDisplay(resourceType), namespace, shownLabel(table))
	for i, section := range table.Sections {
		if i > 0 {
			r.line("")
		}
		columns, cells := styledColumnsAndCells(section.Headers, section.Rows)
		enableNameFlex(section.Headers, columns)
		r.table(columns, cells, available)
	}
}

// SwitchListing renders the listing a switch command indexes into — kx ns —
// with the row you are currently on marked.
//
// The caption on that screen answers "where am I now", read live from
// kubeconfig rather than from the frozen slot (see #240), and that is the
// whole point of the screen. But the caption was the only place it was said:
// every other switch-style listing in kx marks the active row with an arrow
// (kx theme, kx engine, the history cursor in kx state --all), and this one
// marked nothing.
//
// Everything else is IndexedTable's: the same caption, the same status
// coloring, the same column widths. The marker column is the only
// difference, so the switch screen and a `kx get ns` listing of the same
// namespaces cannot drift apart.
func (r *Renderer) SwitchListing(table index.Table, resourceType, current string) {
	r.switchListing(table, resourceType, current, r.width())
}

// switchListing is SwitchListing with the available width injected; see
// indexedTable for why the seam exists.
func (r *Renderer) switchListing(
	table index.Table, resourceType, current string, available int,
) {
	if table.Empty() {
		r.emptyListing(resourceType, current, table.Match)
		return
	}
	columns, cells := styledColumnsAndCells(table.Headers, table.Rows)
	// Before the marker is spliced in below: enableNameFlex finds NAME by its
	// position among the headers, and the marker column shifts everything
	// after the index one place along — set afterwards, the flag would land on
	// the marker instead of the name.
	enableNameFlex(table.Headers, columns)
	r.Caption(kinds.PluralDisplay(resourceType), current, itemLabel(len(table.Rows)))

	// After the index, before the name — where every other marked listing in
	// kx puts it. An unnamed column, so the header row carries no label for
	// something that is a mark rather than a field.
	marked := make([][]Cell, len(cells))
	nameColumn := indexOf(table.Headers, "NAME")
	for i, row := range cells {
		marker := ""
		if current != "" && nameColumn >= 0 && nameColumn < len(table.Rows[i]) &&
			table.Rows[i][nameColumn] == current {
			marker = "→"
		}
		marked[i] = append([]Cell{row[0], Styled(marker, headerStyle)}, row[1:]...)
	}
	r.table(append([]Column{columns[0], {Header: ""}}, columns[1:]...), marked, available)
}

// emptyListing captions a listing that resolved to nothing.
//
// With no --match term there is nothing to explain beyond the absence, so the
// caption says "none found" where a count would go: a bare "0 items" reads as
// silence with a number attached, where kubectl's own "No resources found in
// X namespace" at least says nothing was there.
//
// A term that emptied the listing is different — the caption keeps "0 items"
// and the term goes in a row beneath it, so the caption's shape does not
// change with the result. See render.EmptyMatch.
func (r *Renderer) emptyListing(resourceType, namespace, match string) {
	if match != "" {
		r.EmptyMatch(kinds.PluralDisplay(resourceType), namespace, itemLabel(0), match)
		return
	}
	r.Caption(kinds.PluralDisplay(resourceType), namespace, noneFound)
}

// EmptyListingNotice is the empty listing's caption on stderr, for a listing
// asked for in a format another program reads — names, a template — whose
// stdout must hold nothing of kx's: "Pods · prod · none found" ahead of
// | xargs is a line the reader takes for a name. kubectl reports an empty
// listing on stderr for the same reason.
func (r *Renderer) EmptyListingNotice(resourceType, namespace, match string) {
	if match != "" {
		r.EmptyMatchErr(kinds.PluralDisplay(resourceType), namespace, itemLabel(0), match)
		return
	}
	fmt.Fprintln(r.err, r.style(theme.Muted, strings.Join(captionParts(
		kinds.PluralDisplay(resourceType), namespace, noneFound), " · ")))
}

// emptyLabel is what stands where a count would for a listing that holds
// nothing: the term that emptied it, or noneFound.
func emptyLabel(match string) string {
	if match != "" {
		return NothingMatches(match)
	}
	return noneFound
}

// noneFound is how kx says a listing held nothing, wherever a count would
// otherwise go — the caption on an empty `kx get`, and the same entry seen
// later through `kx state`. One spelling, for the reason AllNamespaces has
// one: they answer the same question.
const noneFound = "none found"

// countLabel is itemLabel with the empty case spelled out. A bare "0 items"
// reads as a miscount rather than as "this found nothing".
func countLabel(count int) string {
	if count == 0 {
		return noneFound
	}
	return itemLabel(count)
}

// styledColumnsAndCells applies status/usage-percentage styling and
// restart-count alignment to a parsed table. Shared by IndexedTable and
// RedrawTable so a live watch table looks identical to a snapshot listing —
// a second copy of this classification would drift from it.
func styledColumnsAndCells(headers []string, rows [][]string) ([]Column, [][]Cell) {
	alignRestarts(rows, indexOf(headers, "RESTARTS"))

	statusCol := indexOf(headers, "STATUS")
	cpuCol := indexOf(headers, "CPU%")
	memCol := indexOf(headers, "MEM%")

	columns := make([]Column, len(headers))
	for i, header := range headers {
		columns[i] = Column{Header: header, Right: rightAligned[header]}
	}

	cells := make([][]Cell, 0, len(rows))
	for _, row := range rows {
		rendered := make([]Cell, len(row))
		for i, value := range row {
			switch {
			case i == statusCol:
				rendered[i] = Styled(value, statusColor(value))
			case i == cpuCol || i == memCol:
				resource := "cpu"
				if i == memCol {
					resource = "memory"
				}
				if style := usagePctColor(value, resource); style != "" {
					rendered[i] = Styled(value, style)
					continue
				}
				rendered[i] = Plain(value)
			default:
				rendered[i] = Plain(value)
			}
		}
		cells = append(cells, rendered)
	}
	return columns, cells
}

// enableNameFlex marks the NAME column to shrink and ellipsize rather than
// let a row wider than the terminal wrap onto a second physical line, which
// costs a listing the one row per resource it reads best as.
//
// It is not what keeps RedrawTable's \x1b[NA cursor-up math right: flexing
// gives up at minFlexWidth and lets the table overflow anyway — an -A watch
// cannot go below about 95 columns — so the count measures the lines the
// table actually took (Renderer.table) instead of assuming one each. No-op
// if there is no NAME column.
func enableNameFlex(headers []string, columns []Column) {
	if idx := indexOf(headers, "NAME"); idx >= 0 && idx < len(columns) {
		columns[idx].Flex = true
	}
}

// Frame is what one redraw drew: the physical lines it took, and the
// terminal size it was fitted to. The next redraw clears it by moving the
// cursor up Lines, which only holds while the terminal is still that width:
// a width change rewraps it. Height is kept so a watch redraws when the
// terminal grows or shrinks, to fit its rows to the new height.
type Frame struct {
	Lines, Width, Height int
}

// RedrawTable clears the previous frame, if any, and reprints a caption plus
// a themed table built from headers/rows the same way IndexedTable renders a
// snapshot listing, returning the new frame for the next call. A no-op
// off-terminal — nothing is written and a zero Frame is returned — the same
// way Status's spinner never runs off a terminal, so piped output and tests
// never receive cursor codes.
//
// footer, when set, is drawn under the table and redrawn with it. It is where
// the standing note about the live view goes: the redraw clears its whole
// frame each time, so anything printed under the table once would be erased on
// the next event, and anything printed above it before the loop drifts away
// from the thing it describes.
func (r *Renderer) RedrawTable(
	headers []string, rows [][]string, previous Frame, footer string, captionParts ...string,
) Frame {
	width, height := r.size()
	return r.redrawTable(headers, rows, previous, isTerminal(r.out), width, height, footer, captionParts...)
}

// redrawTable is RedrawTable with the terminal check and size injected, the
// same seam status() uses (internal/render/status.go:45) so this is testable
// without a real terminal. A height of 0 is no limit.
func (r *Renderer) redrawTable(
	headers []string, rows [][]string, previous Frame, enabled bool, termWidth, termHeight int,
	footer string, caption ...string,
) Frame {
	if !enabled {
		return Frame{}
	}
	switch {
	case previous.Lines == 0:
	case previous.Width != termWidth:
		// Made wider or narrower since the last frame. Most terminals
		// rewrap what is on screen to the new width, so that frame no
		// longer takes the lines it was counted at: moving up the old count
		// overshot into the output above the watch and erased it on
		// widening, and fell short on narrowing. Nothing says where the
		// frame now starts, so the screen is cleared and the frame drawn
		// from its top.
		//
		// A height change alone rewraps nothing and takes the default
		// case: the frame is still its count above the cursor. Clearing
		// from the top there erased the shell output above the watch. On a
		// terminal made shorter than the frame, the move up stops at the
		// top line, which is where a clear from the top would start too.
		// Neither reaches the frame's top lines that the shrink pushed into
		// scrollback, which stay there as part of a copy; clearing
		// scrollback (\x1b[3J) would take the user's whole history with it.
		fmt.Fprint(r.out, "\x1b[H\x1b[J")
	default:
		fmt.Fprintf(r.out, "\x1b[%dA\x1b[J", previous.Lines)
	}
	columns, cells := styledColumnsAndCells(headers, rows)
	enableNameFlex(headers, columns)
	// Laid out from every row, shown or not, so a row scrolling into view
	// does not change the columns' widths.
	//
	// Fitted to the width this was handed rather than to r.width(): the two
	// agree on a terminal, and off one r.width() answers pipeWidth, so no
	// test could make a row wrap and none caught #731.
	widths, fitted := layoutTable(columns, cells, termWidth)

	// The next redraw moves the cursor up by the count, so every part of the
	// frame counts the physical lines it takes rather than the one line it is:
	// counted as one each, a footer wider than the terminal left a line of
	// every frame on screen, and a table wider than it left most of one.
	lines := wrappedLines(strings.Join(captionParts(caption...), " · "), termWidth)
	footerLines := 0
	if footer != "" {
		footerLines = wrappedLines(footer, termWidth)
	}
	shown := fitRows(len(fitted), lineSpan(tableWidth(widths), termWidth),
		termHeight, lines+footerLines, termWidth)

	r.Caption(caption...)
	lines += r.writeTable(columns, widths, fitted[:shown], termWidth)
	if hidden := len(fitted) - shown; hidden > 0 {
		r.Caption(hiddenRowsNote(hidden))
		lines += wrappedLines(hiddenRowsNote(hidden), termWidth)
	}
	if footer != "" {
		r.Caption(footer)
		lines += footerLines
	}
	return Frame{Lines: lines, Width: termWidth, Height: termHeight}
}

// fitRows is how many of rows table rows, each span lines tall, fit in a
// terminal height lines tall beside the fixed lines (caption and footer),
// the header and, when some are left out, the note that counts them. A
// height of 0 is no limit.
//
// A frame taller than the terminal can't be cleared: the cursor-up stops at
// the top of the screen, and every redraw pushed the part above it into
// scrollback as another copy of the table (#732). The first rows are the ones
// kept: the head of the sort, and with no --sort the lowest indexes. Under a
// --sort a hidden row can carry a low index; it stays saved, so the index
// still resolves, and a taller terminal shows it again.
//
// One line is held back from the height: the frame's last line ends in a
// newline, and on the bottom line of the screen that scrolls the whole frame
// up one, its caption off the top.
func fitRows(rows, span, height, fixed, termWidth int) int {
	if height <= 0 {
		return rows
	}
	room := height - 1 - fixed - span
	if rows*span <= room {
		return rows
	}
	// Counted for every row hidden, a number at least as long as the one
	// the note will carry.
	room -= wrappedLines(hiddenRowsNote(rows), termWidth)
	if room < span {
		return 0
	}
	return room / span
}

// hiddenRowsNote is the line under a table cut to fit the terminal.
func hiddenRowsNote(hidden int) string {
	if hidden == 1 {
		return "1 more row doesn't fit — make the terminal taller to see it"
	}
	return fmt.Sprintf("%d more rows don't fit — make the terminal taller to see them", hidden)
}

// wrappedLines is how many terminal lines text takes at width columns: at
// least one, since an empty line is still a line.
func wrappedLines(text string, columns int) int {
	return lineSpan(width(text), columns)
}

// RedrawTable is the package-level wrapper, matching every other render entry point.
func RedrawTable(
	headers []string, rows [][]string, previous Frame, footer string, captionParts ...string,
) Frame {
	return current.RedrawTable(headers, rows, previous, footer, captionParts...)
}

// Redrawing reports whether an in-place redraw actually draws, which it only
// does on a terminal.
//
// Exported for callers whose whole output is a redrawn frame: off-terminal
// RedrawTable writes nothing at all, so a note that would have sat under the
// table has to be printed on its own or the piped output explains nothing.
func Redrawing() bool { return isTerminal(current.out) }

// Resized reports whether the terminal is no longer the size frame was drawn
// at, so a watch can redraw for the new size without waiting for an event:
// until it does, the terminal shows the last frame rewrapped to a width it
// was not laid out for.
func Resized(frame Frame) bool { return current.resized(frame) }

func (r *Renderer) resized(frame Frame) bool {
	if frame.Lines == 0 {
		return false
	}
	width, height := r.size()
	return width != frame.Width || height != frame.Height
}

// KeyValueTable renders a two-column listing, used for labels and annotations.
func (r *Renderer) KeyValueTable(header string, keys []string, values map[string]string) {
	if len(keys) == 0 {
		r.Caption("No " + strings.ToLower(header) + "s")
		return
	}
	columns := []Column{{Header: strings.ToUpper(header)}, {Header: "VALUE"}}
	rows := make([][]Cell, 0, len(keys))
	for _, key := range keys {
		rows = append(rows, []Cell{Plain(key), Styled(values[key], theme.Muted)})
	}
	r.Table(columns, rows)
}

// ThemeList renders the theme registry, previewing each palette in its own
// colors rather than the active theme's, so the list shows what you'd be
// switching to.
func (r *Renderer) ThemeList(active string) {
	names := theme.Names()
	r.Caption("Themes", "", itemLabel(len(names)))

	columns := []Column{{Header: "X", Right: true}, {Header: ""}, {Header: "THEME"}, {Header: "PREVIEW"}}
	rows := make([][]Cell, 0, len(names))
	for position, name := range names {
		rowStyle := theme.Muted
		marker := ""
		if name == active {
			rowStyle = theme.Body
			marker = "→"
		}
		rows = append(rows, []Cell{
			Styled(strconv.Itoa(position+1), rowStyle),
			Styled(marker, theme.Header),
			Styled(name, rowStyle),
			Plain(r.swatch(name)),
		})
	}
	r.Table(columns, rows)
}

// EngineList renders the registered scan engines, marking the current
// default the same way ThemeList marks the active theme. There is no preview
// column — a scan engine has no visual analog to a color swatch.
func (r *Renderer) EngineList(active string) {
	names := scanner.Names()
	r.Caption("Engines", "", itemLabel(len(names)))

	columns := []Column{{Header: "X", Right: true}, {Header: ""}, {Header: "ENGINE"}}
	rows := make([][]Cell, 0, len(names))
	for position, name := range names {
		rowStyle := theme.Muted
		marker := ""
		if name == active {
			rowStyle = theme.Body
			marker = "→"
		}
		rows = append(rows, []Cell{
			Styled(strconv.Itoa(position+1), rowStyle),
			Styled(marker, theme.Header),
			Styled(name, rowStyle),
		})
	}
	r.Table(columns, rows)
}

// swatchParts are the sample words shown in a theme preview, paired with the
// style each is drawn in.
var swatchParts = []struct{ Sample, Style string }{
	{"✓ ok", theme.StatusOK},
	{"! warn", theme.StatusWarn},
	{"✗ error", theme.StatusBad},
	{"header", theme.Header},
	{"body", theme.Body},
	{"muted", theme.Muted},
}

// swatch renders a preview in the named theme's own styles.
//
// The styles are built on the active renderer's lipgloss renderer, so a preview
// degrades with everything else: piping `kx theme` must not emit color just
// because each row builds its own palette.
func (r *Renderer) swatch(name string) string {
	specs, err := theme.Styles(name)
	if err != nil {
		return ""
	}
	styles := buildStyles(r.lip, specs)
	parts := make([]string, 0, len(swatchParts))
	for _, part := range swatchParts {
		parts = append(parts, styles[part.Style].Render(part.Sample))
	}
	return strings.Join(parts, "  ")
}

// markContextsSpan reports whether the given marks were taken in more than
// one kubeconfig context — spansContexts asks the same question of the
// history stack, but a mark has no state.State to read a context off.
func markContextsSpan(marks []state.Mark) bool {
	for _, mark := range marks {
		if mark.Context != marks[0].Context {
			return true
		}
	}
	return false
}

// sharedMarkContext returns the one context every mark was taken in, or ""
// when they disagree — that gets a column instead, the same trade
// sharedContext makes for the history stack — or when none recorded one.
func sharedMarkContext(marks []state.Mark) string {
	if len(marks) == 0 || markContextsSpan(marks) {
		return ""
	}
	return marks[0].Context
}

// MarkList renders the marks currently set, in the shape ThemeList and
// EngineList use for their own registries: a caption naming the count, then a
// plain table. Sorted by name for stable output — Marks() returns a map,
// whose iteration order is not — rather than by index, since a mark carries
// none.
//
// A mark refuses to resolve outside the context it was taken in, so which
// context that is decides whether the mark on screen actually works — and
// `kx mark` is the only place that fact is visible at all. Follows
// StateHistory's convention for the identical problem (see history.go):
// one context shared by every mark captions the table; only a set that
// disagrees earns a CONTEXT column, since a column of identical values would
// say nothing a shared caption hadn't already.
func (r *Renderer) MarkList(marks map[string]state.Mark) {
	if len(marks) == 0 {
		r.Caption("No marks set — run 'kx mark <name> <index>' to create one")
		return
	}
	names := make([]string, 0, len(marks))
	for name := range marks {
		names = append(names, name)
	}
	sort.Strings(names)

	ordered := make([]state.Mark, len(names))
	for i, name := range names {
		ordered[i] = marks[name]
	}
	perRow := markContextsSpan(ordered)
	tagged := anyMarkTagged(ordered)

	r.Caption("Marks", sharedMarkContext(ordered), itemLabel(len(names)))
	columns := []Column{
		{Header: "NAME"}, {Header: "KIND"}, {Header: "RESOURCE"}, {Header: "NAMESPACE"},
	}
	if perRow {
		columns = append(columns, Column{Header: "CONTEXT"})
	}
	if tagged {
		columns = append(columns, Column{Header: "VIA"})
	}
	rows := make([][]Cell, 0, len(names))
	for i, name := range names {
		mark := ordered[i]
		row := []Cell{
			Plain("@" + name),
			Plain(string(mark.Kind)),
			Plain(mark.Name),
			Plain(mark.Namespace),
		}
		if perRow {
			row = append(row, Plain(mark.Context))
		}
		if tagged {
			row = append(row, Plain(markViaCell(mark)))
		}
		rows = append(rows, row)
	}
	r.Table(columns, rows)
}

// anyMarkTagged reports whether an agent took any of the marks, the only shape
// where MarkList's VIA column has anything to say — anyTagged's rule for the
// history stack.
func anyMarkTagged(marks []state.Mark) bool {
	for _, mark := range marks {
		if mark.Source == state.SourceMCP {
			return true
		}
	}
	return false
}

// markViaCell is viaCell for a mark: "kx mcp" for one the mark tool took,
// empty for the user's own.
func markViaCell(mark state.Mark) string {
	if mark.Source == state.SourceMCP {
		return "kx mcp"
	}
	return ""
}
