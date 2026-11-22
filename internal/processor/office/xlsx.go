package office

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// A workbook made for the screen prints badly, in LibreOffice and in Excel
// alike, because nobody set it up for paper:
//
//   - every formatted row prints, so a template with two thousand bordered,
//     empty input rows becomes dozens of blank pages per sheet;
//   - a table wider than the page is cut into strips of columns, each on its
//     own pages, so no page holds a whole row;
//   - the header row prints once, and every later page is a grid of numbers
//     with no names.
//
// prepareXLSX does for each printable sheet what a careful person would do in
// Page Setup before printing, and only what its author did not do already:
//
//   - a print area that ends at the last visible cell holding a value;
//   - every column on the page width, landscape when the sheet is wider than
//     a portrait page, pages flowing down as far as the rows go;
//   - a table too wide to read at that scale goes onto two or three pages
//     side by side instead, with its first column on each of them;
//   - its header row on every page.
//
// A print area, print titles or a fit the author set stay as they are, and a
// sheet with charts or pictures keeps its own extent, which the cells alone do
// not tell. Whatever goes wrong, the document is sent as it came.

// xlsxPartLimit bounds how much of one part is read, so a compressed bomb
// costs a bounded read and then the original file.
const xlsxPartLimit = 256 << 20

const (
	// minScale is the smallest print scale still comfortable to read; a table
	// that fits the page width only below it is split across pages.
	minScale = 0.5
	// portraitScale is how far a sheet may shrink to stay portrait before it
	// turns to landscape.
	portraitScale = 0.85
	// splitScale is what each page of a split table should reach.
	splitScale = 0.6
	// maxSplit bounds the pages one row of a table is spread across.
	maxSplit = 3
	// maxHeaderRow is how far down a header row is looked for: further than
	// this, a "header" is more likely a section of a long form.
	maxHeaderRow = 30
)

var errSkip = errors.New("office: xlsx left as it is")

// textEscaper escapes element text; quotes are fine there and stay as they
// are, the way Excel writes a sheet name.
var textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func prepareXLSX(data []byte) []byte {
	out, err := rewriteXLSX(data)
	if err != nil {
		return data
	}
	return out
}

type xlsxSheet struct {
	name   string
	target string // the part's path in the archive
	index  int    // position among the sheets, what localSheetId counts
	hidden bool
}

func rewriteXLSX(data []byte) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[f.Name] = f
	}

	const workbookPath = "xl/workbook.xml"
	wbFile := files[workbookPath]
	relsFile := files["xl/_rels/workbook.xml.rels"]
	if wbFile == nil || relsFile == nil {
		return nil, errSkip
	}
	workbook, err := readPart(wbFile)
	if err != nil {
		return nil, err
	}
	rels, err := readPart(relsFile)
	if err != nil {
		return nil, err
	}

	sheets, err := workbookSheets(workbook, rels)
	if err != nil {
		return nil, err
	}
	names, err := sheetNames(workbook)
	if err != nil {
		return nil, err
	}

	var newNames strings.Builder
	parts := map[string][]byte{}
	for _, s := range sheets {
		if s.hidden || s.target == "" || files[s.target] == nil {
			continue
		}
		part, err := readPart(files[s.target])
		if err != nil {
			return nil, err
		}
		info, err := scanSheet(part)
		if errors.Is(err, errSkip) {
			continue
		}
		if err != nil {
			return nil, err
		}

		quoted := "'" + strings.ReplaceAll(s.name, "'", "''") + "'"
		area, hasArea := parseArea(names.printArea[s.index])
		if !hasArea && names.printArea[s.index] != "" {
			// An area we cannot read: the sheet prints as it is.
			continue
		}
		var boxes []drawingBox
		if info.drawingID != "" {
			boxes, err = sheetDrawings(files, s.target, info)
			if errors.Is(err, errSkip) {
				if !hasArea {
					// Charts or pictures whose reach we cannot see.
					continue
				}
				boxes = nil
			} else if err != nil {
				return nil, err
			}
		}
		if !hasArea {
			// Charts and pictures print too, and may reach past the last
			// cell.
			for _, b := range boxes {
				info.lastRow, info.lastCol = max(info.lastRow, b.lastRow), max(info.lastCol, b.lastCol)
			}
			if info.lastRow == 0 {
				continue
			}
			area = cellRange{1, 1, info.lastRow, info.lastCol}
			writeName(&newNames, "_xlnm.Print_Area", s.index,
				fmt.Sprintf("%s!$A$1:$%s$%d", quoted, columnName(area.lastCol), area.lastRow))
		}

		if info.authoredFit {
			continue
		}
		setup := planPage(info, area, tableHeader(files, s.target, info, area))
		setup.breaks = keepDrawingsWhole(info, area, setup, boxes)
		updated, err := applyPageSetup(part, setup)
		if errors.Is(err, errSkip) {
			continue
		}
		if err != nil {
			return nil, err
		}
		parts[s.target] = updated
		if names.printTitles[s.index] == "" {
			if titles := setup.titles(quoted); titles != "" {
				writeName(&newNames, "_xlnm.Print_Titles", s.index, titles)
			}
		}
	}
	if newNames.Len() == 0 && len(parts) == 0 {
		return nil, errSkip
	}

	updated := workbook
	if newNames.Len() > 0 {
		if updated, err = insertDefinedNames(workbook, newNames.String()); err != nil {
			return nil, err
		}
	}
	parts[workbookPath] = updated

	var buf bytes.Buffer
	buf.Grow(len(data) + newNames.Len())
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		body, changed := parts[f.Name]
		if !changed {
			if err := zw.Copy(f); err != nil {
				return nil, err
			}
			continue
		}
		header := f.FileHeader
		header.Method = zip.Deflate
		w, err := zw.CreateHeader(&header)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(body); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeName(b *strings.Builder, name string, sheet int, ref string) {
	fmt.Fprintf(b, `<definedName name="%s" localSheetId="%d">`, name, sheet)
	b.WriteString(textEscaper.Replace(ref))
	b.WriteString(`</definedName>`)
}

func readPart(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, xlsxPartLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > xlsxPartLimit {
		return nil, errSkip
	}
	return data, nil
}

// partRelations maps relationship ids to archive paths, resolving targets
// against the directory of the part the relations belong to.
func partRelations(rels []byte, dir string) (map[string]string, error) {
	targets := map[string]string{}
	dec := xml.NewDecoder(bytes.NewReader(rels))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return targets, nil
		}
		if err != nil {
			return nil, err
		}
		el, ok := tok.(xml.StartElement)
		if !ok || el.Name.Local != "Relationship" {
			continue
		}
		if attr(el, "TargetMode") == "External" {
			continue
		}
		target := attr(el, "Target")
		if target == "" {
			continue
		}
		if strings.HasPrefix(target, "/") {
			target = strings.TrimPrefix(target, "/")
		} else {
			target = path.Join(dir, target)
		}
		targets[attr(el, "Id")] = target
	}
}

// workbookSheets lists the sheets in workbook order with the archive path of
// each one's part.
func workbookSheets(workbook, rels []byte) ([]xlsxSheet, error) {
	targets, err := partRelations(rels, "xl")
	if err != nil {
		return nil, err
	}
	var sheets []xlsxSheet
	dec := xml.NewDecoder(bytes.NewReader(workbook))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return sheets, nil
		}
		if err != nil {
			return nil, err
		}
		el, ok := tok.(xml.StartElement)
		if !ok || el.Name.Local != "sheet" {
			continue
		}
		s := xlsxSheet{index: len(sheets)}
		for _, a := range el.Attr {
			switch {
			case a.Name.Local == "name":
				s.name = a.Value
			case a.Name.Local == "state":
				s.hidden = a.Value != "visible"
			case a.Name.Local == "id" && a.Name.Space != "":
				s.target = targets[a.Value]
			}
		}
		sheets = append(sheets, s)
	}
}

type definedNames struct {
	printArea   map[int]string
	printTitles map[int]string
}

// sheetNames reads the print areas and print titles the author set, by sheet.
func sheetNames(workbook []byte) (definedNames, error) {
	names := definedNames{printArea: map[int]string{}, printTitles: map[int]string{}}
	dec := xml.NewDecoder(bytes.NewReader(workbook))
	var current map[int]string
	var sheet int
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return definedNames{}, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			if el.Name.Local != "definedName" {
				continue
			}
			var into map[int]string
			switch name := attr(el, "name"); {
			case strings.EqualFold(name, "_xlnm.Print_Area"):
				into = names.printArea
			case strings.EqualFold(name, "_xlnm.Print_Titles"):
				into = names.printTitles
			default:
				continue
			}
			id, err := strconv.Atoi(attr(el, "localSheetId"))
			if err != nil {
				// A workbook-wide print area or title is not one LibreOffice
				// reads per sheet; leave such a file to it.
				return definedNames{}, errSkip
			}
			current, sheet = into, id
			text.Reset()
		case xml.CharData:
			if current != nil {
				text.Write(el)
			}
		case xml.EndElement:
			if el.Name.Local == "definedName" && current != nil {
				current[sheet] = strings.TrimSpace(text.String())
				if current[sheet] == "" {
					current[sheet] = "?"
				}
				current = nil
			}
		}
	}
}

type cellRange struct {
	firstRow, firstCol, lastRow, lastCol int
}

var areaPattern = regexp.MustCompile(`!\$?([A-Za-z]{1,3})\$?([0-9]{1,7}):\$?([A-Za-z]{1,3})\$?([0-9]{1,7})$`)

// parseArea reads a print area of one rectangle, the only kind sized here.
func parseArea(ref string) (cellRange, bool) {
	if ref == "" || strings.Contains(ref, ",") {
		return cellRange{}, false
	}
	m := areaPattern.FindStringSubmatch(ref)
	if m == nil {
		return cellRange{}, false
	}
	c1, r1, ok1 := splitRef(m[1] + m[2])
	c2, r2, ok2 := splitRef(m[3] + m[4])
	if !ok1 || !ok2 || r2 < r1 || c2 < c1 {
		return cellRange{}, false
	}
	return cellRange{r1, c1, r2, c2}, true
}

// sheetInfo is what one pass over a sheet tells about printing it.
type sheetInfo struct {
	lastRow, lastCol int    // the last visible cell holding a value
	drawingID        string // the relation of the sheet's charts and pictures

	colWidths     map[int]float64 // in characters, as Excel stores them
	hiddenCols    map[int]bool
	defaultWidth  float64
	rowHeights    map[int]float64 // in points, the rows that set their own
	defaultHeight float64

	// authoredFit is a fit, scale or page break the author chose.
	authoredFit bool
	paperSize   string
	marginsIn   float64 // left plus right, in inches
	marginsVIn  float64 // top plus bottom, in inches

	autoFilter string // the autoFilter's range, if the sheet has one
	frozenRows int
	tableIDs   []string
}

// maxTrackedCells bounds the filled cells remembered for merges.
const maxTrackedCells = 1 << 20

func cellKey(row, col int) int64 { return int64(row)<<15 | int64(col) }

// scanSheet reads a sheet once. A formula that answers "" holds nothing; one
// with no cached answer might hold anything, so it counts.
func scanSheet(part []byte) (sheetInfo, error) {
	info := sheetInfo{
		colWidths:     map[int]float64{},
		hiddenCols:    map[int]bool{},
		defaultWidth:  8.43,
		rowHeights:    map[int]float64{},
		defaultHeight: 15,
		marginsIn:     1.5, // LibreOffice's 2 cm a side, near enough
		marginsVIn:    1.5,
	}
	dec := xml.NewDecoder(bytes.NewReader(part))
	var (
		row, col               int
		rowHidden              bool
		inCell                 bool
		cellType               string
		hasFormula, hasValue   bool
		value, inline          strings.Builder
		inV, inT, inIS, inData bool
		// filledCells lets a merged range count when its first cell holds
		// something: the text of B1 merged over B1:E1 prints across all four.
		filledCells = map[int64]bool{}
		tooMany     bool
		merges      []cellRange
	)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			for _, m := range merges {
				filled := filledCells[cellKey(m.firstRow, m.firstCol)]
				if tooMany {
					// Past what we keep track of, a merge that starts
					// inside the printed cells counts.
					filled = m.firstRow <= info.lastRow && m.firstCol <= info.lastCol
				}
				if filled {
					info.lastRow = max(info.lastRow, m.lastRow)
					info.lastCol = max(info.lastCol, m.lastCol)
				}
			}
			return info, nil
		}
		if err != nil {
			return sheetInfo{}, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "drawing":
				for _, a := range el.Attr {
					if a.Name.Local == "id" && a.Name.Space != "" {
						info.drawingID = a.Value
					}
				}
				if info.drawingID == "" {
					return sheetInfo{}, errSkip
				}
			case "pageSetUpPr":
				if attrTrue(el, "fitToPage") {
					info.authoredFit = true
				}
			case "pageSetup":
				if s := attr(el, "scale"); s != "" && s != "100" {
					info.authoredFit = true
				}
				info.paperSize = attr(el, "paperSize")
			case "rowBreaks", "colBreaks":
				info.authoredFit = true
			case "pageMargins":
				l, errL := strconv.ParseFloat(attr(el, "left"), 64)
				r, errR := strconv.ParseFloat(attr(el, "right"), 64)
				if errL == nil && errR == nil && l >= 0 && r >= 0 && l+r < 6 {
					info.marginsIn = l + r
				}
				t, errT := strconv.ParseFloat(attr(el, "top"), 64)
				b, errB := strconv.ParseFloat(attr(el, "bottom"), 64)
				if errT == nil && errB == nil && t >= 0 && b >= 0 && t+b < 8 {
					info.marginsVIn = t + b
				}
			case "sheetFormatPr":
				if w, err := strconv.ParseFloat(attr(el, "defaultColWidth"), 64); err == nil && w > 0 {
					info.defaultWidth = w
				} else if w, err := strconv.ParseFloat(attr(el, "baseColWidth"), 64); err == nil && w > 0 {
					info.defaultWidth = w + 0.71
				}
				if h, err := strconv.ParseFloat(attr(el, "defaultRowHeight"), 64); err == nil && h > 0 {
					info.defaultHeight = h
				}
			case "pane":
				state := attr(el, "state")
				if state == "frozen" || state == "frozenSplit" {
					if y, err := strconv.ParseFloat(attr(el, "ySplit"), 64); err == nil && y >= 1 {
						info.frozenRows = int(y)
					}
				}
			case "mergeCell":
				first, last, _ := strings.Cut(attr(el, "ref"), ":")
				c1, r1, ok1 := splitRef(first)
				c2, r2, ok2 := splitRef(last)
				if ok1 && ok2 && r2 >= r1 && c2 >= c1 {
					merges = append(merges, cellRange{r1, c1, r2, c2})
				}
			case "autoFilter":
				if !inData {
					info.autoFilter = attr(el, "ref")
				}
			case "tablePart":
				for _, a := range el.Attr {
					if a.Name.Local == "id" && a.Name.Space != "" {
						info.tableIDs = append(info.tableIDs, a.Value)
					}
				}
			case "col":
				lo, _ := strconv.Atoi(attr(el, "min"))
				hi, _ := strconv.Atoi(attr(el, "max"))
				if lo < 1 || hi < lo || hi > 16384 {
					continue
				}
				width, werr := strconv.ParseFloat(attr(el, "width"), 64)
				hidden := attrTrue(el, "hidden") || (werr == nil && width == 0)
				// A run over the rest of the sheet is a style, not columns
				// anyone sees; only the ones in reach are worth a map entry.
				for c := lo; c <= min(hi, lo+1024); c++ {
					if hidden {
						info.hiddenCols[c] = true
					} else if werr == nil {
						info.colWidths[c] = width
					}
				}
			case "sheetData":
				inData = true
			case "row":
				if r, err := strconv.Atoi(attr(el, "r")); err == nil {
					row = r
				} else {
					row++
				}
				col = 0
				rowHidden = attrTrue(el, "hidden")
				if rowHidden {
					info.rowHeights[row] = 0
				} else if h, err := strconv.ParseFloat(attr(el, "ht"), 64); err == nil && h >= 0 {
					info.rowHeights[row] = h
				}
			case "c":
				if ref := attr(el, "r"); ref != "" {
					c, r, ok := splitRef(ref)
					if !ok {
						return sheetInfo{}, errSkip
					}
					col, row = c, r
				} else {
					col++
				}
				inCell = true
				cellType = attr(el, "t")
				hasFormula, hasValue = false, false
				value.Reset()
				inline.Reset()
			case "f":
				hasFormula = true
			case "v":
				inV, hasValue = true, true
			case "is":
				inIS = true
			case "t":
				inT = inIS
			}
		case xml.CharData:
			if inV {
				value.Write(el)
			} else if inT {
				inline.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "sheetData":
				inData = false
			case "v":
				inV = false
			case "t":
				inT = false
			case "is":
				inIS = false
			case "c":
				if !inCell {
					continue
				}
				inCell = false
				filled := value.Len() > 0 ||
					strings.TrimSpace(inline.String()) != "" ||
					(hasFormula && !hasValue)
				// A shared string is an index; the text it points at is
				// rarely empty, so the index alone counts.
				if cellType == "s" && hasValue {
					filled = true
				}
				if filled && !rowHidden && !info.hiddenCols[col] {
					info.lastRow = max(info.lastRow, row)
					info.lastCol = max(info.lastCol, col)
					if len(filledCells) < maxTrackedCells {
						filledCells[cellKey(row, col)] = true
					} else {
						tooMany = true
					}
				}
			}
		}
	}
}

// sheetRelations maps a sheet's relationship ids to archive paths.
func sheetRelations(files map[string]*zip.File, sheetPath string) map[string]string {
	f := files[path.Join(path.Dir(sheetPath), "_rels", path.Base(sheetPath)+".rels")]
	if f == nil {
		return nil
	}
	rels, err := readPart(f)
	if err != nil {
		return nil
	}
	targets, _ := partRelations(rels, path.Dir(sheetPath))
	return targets
}

// emuPerPoint converts DrawingML's English Metric Units.
const emuPerPoint = 12700

// drawingBox is where one chart or picture sits, in 1-based cells, and how
// tall it is in points.
type drawingBox struct {
	firstRow, lastRow, lastCol int
	height                     float64
}

// sheetDrawings places the sheet's charts and pictures on its cells. errSkip
// means one is placed where cells cannot tell.
func sheetDrawings(files map[string]*zip.File, sheetPath string, info sheetInfo) (boxes []drawingBox, err error) {
	f := files[sheetRelations(files, sheetPath)[info.drawingID]]
	if f == nil {
		return nil, errSkip
	}
	part, err := readPart(f)
	if err != nil {
		return nil, err
	}

	type marker struct{ col, row, colOff, rowOff int64 }
	var (
		from, to marker
		target   *marker
		field    string
		cx, cy   int64
		anchor   string
		depth    int // anchors nest inside group shapes; only the outer counts
	)
	dec := xml.NewDecoder(bytes.NewReader(part))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return boxes, nil
		}
		if err != nil {
			return nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "absoluteAnchor":
				return nil, errSkip
			case "twoCellAnchor", "oneCellAnchor":
				depth++
				if depth == 1 {
					anchor, from, to, cx, cy = el.Name.Local, marker{}, marker{}, 0, 0
				}
			case "from":
				target = &from
			case "to":
				target = &to
			case "col", "row", "colOff", "rowOff":
				field = el.Name.Local
			case "ext":
				// The anchor's own size comes before its shape, whose frame
				// has an ext of its own.
				if depth == 1 && anchor == "oneCellAnchor" && target == nil && cx == 0 && cy == 0 {
					cx, _ = strconv.ParseInt(attr(el, "cx"), 10, 64)
					cy, _ = strconv.ParseInt(attr(el, "cy"), 10, 64)
				}
			}
		case xml.CharData:
			if target == nil || field == "" {
				continue
			}
			n, err := strconv.ParseInt(strings.TrimSpace(string(el)), 10, 64)
			if err != nil {
				continue
			}
			switch field {
			case "col":
				target.col = n
			case "row":
				target.row = n
			case "colOff":
				target.colOff = n
			case "rowOff":
				target.rowOff = n
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "from", "to":
				target = nil
			case "col", "row", "colOff", "rowOff":
				field = ""
			case "twoCellAnchor", "oneCellAnchor":
				depth--
				if depth != 0 {
					continue
				}
				// Markers count from 0; the cell a drawing ends in prints.
				first := int(from.row) + 1
				r, c := int(to.row)+1, int(to.col)+1
				var height float64
				if anchor == "oneCellAnchor" {
					c = info.columnAt(int(from.col)+1, float64(from.colOff+cx)/emuPerPoint)
					r = info.rowAt(first, float64(from.rowOff+cy)/emuPerPoint)
					height = float64(cy) / emuPerPoint
				}
				if first < 1 || r < first || r > 1048576 || c > 16384 {
					return nil, errSkip
				}
				if anchor == "twoCellAnchor" {
					for row := first; row <= r; row++ {
						height += info.rowHeight(row)
					}
				}
				boxes = append(boxes, drawingBox{firstRow: first, lastRow: r, lastCol: c, height: height})
			}
		}
	}
}

// columnAt is the column a span of points starting at column from ends in.
func (info sheetInfo) columnAt(from int, points float64) int {
	c := from
	for ; c < 16384; c++ {
		if !info.hiddenCols[c] {
			w, ok := info.colWidths[c]
			if !ok {
				w = info.defaultWidth
			}
			points -= columnPoints(w)
		}
		if points <= 0 {
			break
		}
	}
	return c
}

// rowHeight is how tall a row prints, in points; a hidden row is 0.
func (info sheetInfo) rowHeight(r int) float64 {
	if h, ok := info.rowHeights[r]; ok {
		return h
	}
	return info.defaultHeight
}

// rowAt is the row a span of points starting at row from ends in.
func (info sheetInfo) rowAt(from int, points float64) int {
	r := from
	for ; r < 1048576; r++ {
		points -= info.rowHeight(r)
		if points <= 0 {
			break
		}
	}
	return r
}

// tableHeader finds the row that names a table's columns: the autofilter's
// first row, else an Excel table's, else the last frozen row. 0 is none.
func tableHeader(files map[string]*zip.File, sheetPath string, info sheetInfo, area cellRange) int {
	inArea := func(row int) bool {
		return row >= area.firstRow && row < area.lastRow && row <= maxHeaderRow
	}
	if _, r, ok := firstCell(info.autoFilter); ok && inArea(r) {
		return r
	}
	if len(info.tableIDs) > 0 {
		targets := sheetRelations(files, sheetPath)
		for _, id := range info.tableIDs {
			if r := tablePartHeader(files[targets[id]]); inArea(r) {
				return r
			}
		}
	}
	if inArea(info.frozenRows) {
		return info.frozenRows
	}
	return 0
}

func tablePartHeader(f *zip.File) int {
	if f == nil {
		return 0
	}
	part, err := readPart(f)
	if err != nil {
		return 0
	}
	dec := xml.NewDecoder(bytes.NewReader(part))
	for {
		tok, err := dec.Token()
		if err != nil {
			return 0
		}
		if el, ok := tok.(xml.StartElement); ok && el.Name.Local == "table" {
			if attr(el, "headerRowCount") == "0" {
				return 0
			}
			_, r, _ := firstCell(attr(el, "ref"))
			return r
		}
	}
}

// firstCell reads the top-left cell of a range like "A5:H100".
func firstCell(ref string) (col, row int, ok bool) {
	first, _, _ := strings.Cut(ref, ":")
	if first == "" {
		return 0, 0, false
	}
	return splitRef(first)
}

// pageSetup is what applyPageSetup writes into a sheet.
type pageSetup struct {
	landscape bool
	pagesWide int
	headerRow int // repeated on every page; 0 is none
	keyColumn int // repeated on every page of a split row; 0 is none

	scale      float64 // the print scale the fit comes to, at most 1
	pageHeight float64 // printable height in points
	breaks     []int   // rows a page ends after, to keep a drawing whole
}

func (p pageSetup) titles(sheet string) string {
	var parts []string
	if p.keyColumn > 0 {
		c := columnName(p.keyColumn)
		parts = append(parts, fmt.Sprintf("%s!$%s:$%s", sheet, c, c))
	}
	if p.headerRow > 0 {
		parts = append(parts, fmt.Sprintf("%s!$%d:$%d", sheet, p.headerRow, p.headerRow))
	}
	return strings.Join(parts, ",")
}

// Paper widths in points, portrait; the long side is the landscape width.
var paperPoints = map[string][2]float64{
	"":   {612, 792}, // Excel's default when none is named: Letter
	"1":  {612, 792},
	"5":  {612, 1008}, // Legal
	"8":  {842, 1191}, // A3
	"9":  {595, 842},  // A4
	"11": {420, 595},  // A5
}

// columnPoints is how wide a column of w characters prints: Excel stores
// widths in widths of the digit 0 of the default font, 7 pixels for
// Calibri 11, plus 5 pixels of padding.
func columnPoints(w float64) float64 {
	return (w*7 + 5) * 0.75
}

func planPage(info sheetInfo, area cellRange, header int) pageSetup {
	paper, ok := paperPoints[info.paperSize]
	if !ok {
		paper = paperPoints["9"]
	}
	margins := info.marginsIn * 72
	portrait, landscape := paper[0]-margins, paper[1]-margins

	var width, keyWidth float64
	key := 0
	for c := area.firstCol; c <= area.lastCol; c++ {
		if info.hiddenCols[c] {
			continue
		}
		w, ok := info.colWidths[c]
		if !ok {
			w = info.defaultWidth
		}
		width += columnPoints(w)
		if key == 0 {
			key, keyWidth = c, columnPoints(w)
		}
	}

	marginsV := info.marginsVIn * 72
	setup := pageSetup{pagesWide: 1, headerRow: header, scale: 1, pageHeight: paper[1] - marginsV}
	if width == 0 || portrait/width >= portraitScale {
		// Fits upright, or nearly: a slightly smaller portrait page reads
		// better than a landscape one, and holds more rows.
		setup.scale = min(1, portrait/max(width, 1))
		return setup
	}
	setup.landscape = true
	setup.pageHeight = paper[0] - marginsV
	setup.scale = min(1, landscape/width)
	if setup.scale >= minScale || header == 0 || keyWidth*3 > width {
		return setup
	}
	// Each extra page carries the key column again, so it holds a little
	// less of the rest.
	for n := 2; n <= maxSplit; n++ {
		setup.pagesWide = n
		setup.scale = min(1, landscape/((width-keyWidth)/float64(n)+keyWidth))
		if setup.scale >= splitScale {
			break
		}
	}
	setup.keyColumn = key
	return setup
}

// pageSafety leaves room for rows that print a little taller than the
// sheet says (wrapped text, a font LibreOffice measures anew).
const pageSafety = 0.95

// keepDrawingsWhole finds where pages will end and moves a chart or picture
// that one would cut to the top of the next page, if it fits there. It
// returns the rows a page should end after.
func keepDrawingsWhole(info sheetInfo, area cellRange, p pageSetup, boxes []drawingBox) []int {
	if len(boxes) == 0 || p.scale <= 0 || p.pageHeight <= 0 {
		return nil
	}
	// All in unscaled points: one page holds this much of the sheet.
	avail := p.pageHeight * pageSafety / p.scale
	var header float64
	if p.headerRow >= area.firstRow {
		header = info.rowHeight(p.headerRow)
	}
	starts := map[int]float64{} // first row -> the tallest drawing starting there
	for _, b := range boxes {
		if b.firstRow > area.firstRow && b.lastRow <= area.lastRow && b.height+header <= avail {
			starts[b.firstRow] = max(starts[b.firstRow], b.height)
		}
	}
	if len(starts) == 0 {
		return nil
	}
	var breaks []int
	used := 0.0
	newPage := func(r int) {
		used = 0
		if header > 0 && r > p.headerRow {
			used = header
		}
	}
	for r := area.firstRow; r <= area.lastRow; r++ {
		if h, ok := starts[r]; ok && used+h > avail && used > header {
			breaks = append(breaks, r-1)
			newPage(r)
		}
		h := info.rowHeight(r)
		if used+h > avail && used > header {
			newPage(r)
		}
		used += h
	}
	return breaks
}

// applyPageSetup writes the fit into the sheet's own XML, as text, so all
// else stays byte for byte. A prefixed (namespaced) sheet is left alone.
func applyPageSetup(part []byte, p pageSetup) ([]byte, error) {
	s := string(part)
	if findTag(s, "worksheet", 0) < 0 {
		return nil, errSkip
	}
	s, err := setFitToPage(s)
	if err != nil {
		return nil, err
	}
	orientation := "portrait"
	if p.landscape {
		orientation = "landscape"
	}
	attrs := [][2]string{{"orientation", orientation}, {"fitToWidth", strconv.Itoa(p.pagesWide)}, {"fitToHeight", "0"}}
	if p.pagesWide > 1 {
		// The pages of one row band sit next to each other, not after all
		// the rows of the first strip.
		attrs = append(attrs, [2]string{"pageOrder", "overThenDown"})
	}
	s, err = setPageSetup(s, attrs)
	if err != nil {
		return nil, err
	}
	if len(p.breaks) > 0 {
		if s, err = addRowBreaks(s, p.breaks); err != nil {
			return nil, err
		}
	}
	return []byte(s), nil
}

// findTag finds the start of an element named exactly name ("<sheetPr" and
// not "<sheetProtection"), from offset from.
func findTag(s, name string, from int) int {
	for from <= len(s) {
		i := strings.Index(s[from:], "<"+name)
		if i < 0 {
			return -1
		}
		at := from + i
		next := at + 1 + len(name)
		if next < len(s) && strings.ContainsRune(" \t\r\n/>", rune(s[next])) {
			return at
		}
		from = next
	}
	return -1
}

func tagEnd(s string, start int) int {
	i := strings.IndexByte(s[start:], '>')
	if i < 0 {
		return -1
	}
	return start + i
}

var fitAttr = regexp.MustCompile(`\sfitToPage="[^"]*"`)

// setFitToPage turns on sheetPr/pageSetUpPr/@fitToPage, the switch that
// makes Excel and LibreOffice read the fitTo* numbers at all.
func setFitToPage(s string) (string, error) {
	const pr = `<pageSetUpPr fitToPage="1"/>`
	at := findTag(s, "sheetPr", 0)
	if at < 0 {
		ws := findTag(s, "worksheet", 0)
		end := tagEnd(s, ws)
		if end < 0 {
			return "", errSkip
		}
		return s[:end+1] + "<sheetPr>" + pr + "</sheetPr>" + s[end+1:], nil
	}
	end := tagEnd(s, at)
	if end < 0 {
		return "", errSkip
	}
	if s[end-1] == '/' {
		return s[:end-1] + ">" + pr + "</sheetPr>" + s[end+1:], nil
	}
	closing := strings.Index(s[end:], "</sheetPr>")
	if closing < 0 {
		return "", errSkip
	}
	closing += end
	if p := findTag(s[:closing], "pageSetUpPr", end); p >= 0 {
		pEnd := tagEnd(s, p)
		tag := s[p : pEnd+1]
		if fitAttr.MatchString(tag) {
			tag = fitAttr.ReplaceAllString(tag, ` fitToPage="1"`)
		} else {
			tag = "<pageSetUpPr fitToPage=\"1\"" + tag[len("<pageSetUpPr"):]
		}
		return s[:p] + tag + s[pEnd+1:], nil
	}
	return s[:closing] + pr + s[closing:], nil
}

var attrPattern = regexp.MustCompile(`([A-Za-z_][\w:.-]*)="([^"]*)"`)

// The elements that come after pageSetup in a worksheet, in schema order.
var afterPageSetup = []string{
	"headerFooter", "rowBreaks", "colBreaks", "customProperties", "cellWatches",
	"ignoredErrors", "smartTags", "drawing", "legacyDrawing", "legacyDrawingHF",
	"drawingHF", "picture", "oleObjects", "controls", "webPublishItems",
	"tableParts", "extLst",
}

// setPageSetup sets attrs on the sheet's pageSetup, keeping the ones it
// does not name (paper size, printer settings) and dropping a scale, which
// would override the fit; or adds a pageSetup where the schema wants it.
func setPageSetup(s string, attrs [][2]string) (string, error) {
	set := map[string]bool{"scale": true}
	var b strings.Builder
	b.WriteString("<pageSetup")
	for _, a := range attrs {
		set[a[0]] = true
		fmt.Fprintf(&b, ` %s="%s"`, a[0], a[1])
	}

	if at := findTag(s, "pageSetup", 0); at >= 0 {
		end := tagEnd(s, at)
		if end < 0 || s[end-1] != '/' || strings.ContainsRune(s[at:end], '\'') {
			return "", errSkip
		}
		for _, m := range attrPattern.FindAllStringSubmatch(s[at:end], -1) {
			if !set[m[1]] {
				fmt.Fprintf(&b, ` %s="%s"`, m[1], m[2])
			}
		}
		b.WriteString("/>")
		return s[:at] + b.String() + s[end+1:], nil
	}
	b.WriteString("/>")
	at := strings.LastIndex(s, "</worksheet>")
	for _, name := range afterPageSetup {
		if i := findTag(s, name, 0); i >= 0 {
			at = i
			break
		}
	}
	if at < 0 {
		return "", errSkip
	}
	return s[:at] + b.String() + s[at:], nil
}

// The elements that come after rowBreaks in a worksheet, in schema order.
var afterRowBreaks = []string{
	"colBreaks", "customProperties", "cellWatches", "ignoredErrors", "smartTags",
	"drawing", "legacyDrawing", "legacyDrawingHF", "drawingHF", "picture",
	"oleObjects", "controls", "webPublishItems", "tableParts", "extLst",
}

// addRowBreaks adds manual page breaks after the given rows. A sheet with
// breaks of its own never gets here: those count as the author's fit.
func addRowBreaks(s string, rows []int) (string, error) {
	if findTag(s, "rowBreaks", 0) >= 0 {
		return "", errSkip
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<rowBreaks count="%d" manualBreakCount="%d">`, len(rows), len(rows))
	for _, r := range rows {
		fmt.Fprintf(&b, `<brk id="%d" max="16383" man="1"/>`, r)
	}
	b.WriteString(`</rowBreaks>`)
	at := strings.LastIndex(s, "</worksheet>")
	for _, name := range afterRowBreaks {
		if i := findTag(s, name, 0); i >= 0 {
			at = i
			break
		}
	}
	if at < 0 {
		return "", errSkip
	}
	return s[:at] + b.String() + s[at:], nil
}

var refPattern = regexp.MustCompile(`^\$?([A-Za-z]{1,3})\$?([0-9]{1,7})$`)

// splitRef reads a cell reference like "AB12" as column 28, row 12.
func splitRef(ref string) (col, row int, ok bool) {
	m := refPattern.FindStringSubmatch(ref)
	if m == nil {
		return 0, 0, false
	}
	for _, ch := range strings.ToUpper(m[1]) {
		col = col*26 + int(ch-'A'+1)
	}
	row, err := strconv.Atoi(m[2])
	if err != nil || row < 1 || col > 16384 {
		return 0, 0, false
	}
	return col, row, true
}

func columnName(n int) string {
	var b []byte
	for n > 0 {
		n--
		b = append([]byte{byte('A' + n%26)}, b...)
		n /= 26
	}
	return string(b)
}

func attr(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Local == name && a.Name.Space == "" {
			return a.Value
		}
	}
	return ""
}

func attrTrue(el xml.StartElement, name string) bool {
	v := attr(el, name)
	return v == "1" || v == "true"
}

// insertDefinedNames adds names to the workbook's definedNames, creating the
// element where the schema wants it when there is none. The workbook is
// edited as text so everything else in it stays byte for byte; a prefixed
// (namespaced) workbook is left alone.
func insertDefinedNames(workbook []byte, names string) ([]byte, error) {
	s := string(workbook)
	if strings.Contains(s, ":definedNames") || strings.Contains(s, ":sheets>") {
		return nil, errSkip
	}
	if i := findTag(s, "definedNames", 0); i >= 0 {
		end := tagEnd(s, i)
		if end < 0 {
			return nil, errSkip
		}
		if s[end-1] == '/' {
			// <definedNames/>, or <definedNames /> as openpyxl writes it.
			return []byte(s[:i] + "<definedNames>" + names + "</definedNames>" + s[end+1:]), nil
		}
		return []byte(s[:end+1] + names + s[end+1:]), nil
	}
	// definedNames follows sheets, functionGroups and externalReferences.
	at := -1
	for _, end := range []string{"</externalReferences>", "</functionGroups>", "</sheets>"} {
		if i := strings.Index(s, end); i >= 0 {
			at = i + len(end)
			break
		}
	}
	if at < 0 {
		return nil, errSkip
	}
	return []byte(s[:at] + "<definedNames>" + names + "</definedNames>" + s[at:]), nil
}
