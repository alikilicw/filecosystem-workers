package office

import (
	"archive/zip"
	"bytes"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const testRels = `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="/xl/worksheets/sheet2.xml"/>
<Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet3.xml"/>
<Relationship Id="rId4" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet4.xml"/>
<Relationship Id="rId5" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet5.xml"/>
<Relationship Id="rId6" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet6.xml"/>
</Relationships>`

func testWorkbook(definedNames string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
<sheets>
<sheet name="Data" sheetId="1" r:id="rId1"/>
<sheet name="Bob's &amp; co" sheetId="2" r:id="rId2"/>
<sheet name="Lists" sheetId="3" state="hidden" r:id="rId3"/>
<sheet name="Chart" sheetId="4" r:id="rId4"/>
<sheet name="Wide" sheetId="5" r:id="rId5"/>
<sheet name="Fitted" sheetId="6" r:id="rId6"/>
</sheets>` + definedNames + `<calcPr calcId="191029"/>
</workbook>`
}

// Data: a header and values to D3 under an autofilter, then 500 formatted
// rows whose formulas answer "", a hidden helper column answering 0 on every
// row, and a hidden row with a value.
func dataSheet() string {
	var b strings.Builder
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetPr><tabColor rgb="FF00FF00"/></sheetPr><cols><col min="6" max="6" hidden="1"/></cols><sheetData>`)
	b.WriteString(`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="inlineStr"><is><t>Amount</t></is></c></row>`)
	b.WriteString(`<row r="2"><c r="A2"><v>1</v></c><c r="B2" t="inlineStr"><is><t>  </t></is></c></row>`)
	b.WriteString(`<row r="3"><c r="A3"><v>2</v></c><c r="D3" t="str"><f>A3&amp;"x"</f><v>2x</v></c></row>`)
	for r := 4; r <= 500; r++ {
		row := strconv.Itoa(r)
		b.WriteString(`<row r="` + row + `"><c r="A` + row + `" s="3"/><c r="B` + row + `" t="str"><f>IF(A` + row + `="","",A` + row + `)</f><v></v></c><c r="F` + row + `"><f>0</f><v>0</v></c></row>`)
	}
	b.WriteString(`<row r="600" hidden="1"><c r="Z600"><v>9</v></c></row>`)
	b.WriteString(`</sheetData><autoFilter ref="A1:D500"/><pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/><pageSetup paperSize="9" scale="100" orientation="portrait" r:id="rId9"/></worksheet>`)
	return b.String()
}

const refLessSheet = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>
<row><c><v>1</v></c><c><v>2</v></c></row>
<row><c/><c/><c><f>NOW()</f></c></row>
</sheetData></worksheet>`

const chartSheet = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheetData>
<row r="1"><c r="A1"><v>1</v></c></row></sheetData><drawing r:id="rId1"/></worksheet>`

// Wide: a title, a frozen header on row 3 and 14 columns of 20 characters,
// far wider than a landscape page.
func wideSheet() string {
	var b strings.Builder
	b.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetPr/><sheetViews><sheetView workbookViewId="0"><pane ySplit="3" topLeftCell="A4" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews><cols><col min="1" max="14" width="20" customWidth="1"/></cols><sheetData>`)
	b.WriteString(`<row r="1"><c r="A1" t="inlineStr"><is><t>Report</t></is></c></row>`)
	for r := 3; r <= 40; r++ {
		row := strconv.Itoa(r)
		b.WriteString(`<row r="` + row + `">`)
		for c := 1; c <= 14; c++ {
			b.WriteString(`<c r="` + columnName(c) + row + `"><v>1</v></c>`)
		}
		b.WriteString(`</row>`)
	}
	b.WriteString(`</sheetData><headerFooter/></worksheet>`)
	return b.String()
}

const fittedSheet = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetPr><pageSetUpPr fitToPage="1"/></sheetPr><sheetData>
<row r="1"><c r="A1"><v>1</v></c></row></sheetData><pageSetup orientation="portrait" fitToWidth="1" fitToHeight="1"/></worksheet>`

func buildXLSX(t *testing.T, workbook string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"[Content_Types].xml":        `<Types/>`,
		"xl/workbook.xml":            workbook,
		"xl/_rels/workbook.xml.rels": testRels,
		"xl/worksheets/sheet1.xml":   dataSheet(),
		"xl/worksheets/sheet2.xml":   refLessSheet,
		"xl/worksheets/sheet3.xml":   refLessSheet,
		"xl/worksheets/sheet4.xml":   chartSheet,
		"xl/worksheets/sheet5.xml":   wideSheet(),
		"xl/worksheets/sheet6.xml":   fittedSheet,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func readParts(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{}
	for _, f := range zr.File {
		b, err := readPart(f)
		if err != nil {
			t.Fatal(err)
		}
		parts[f.Name] = string(b)
	}
	return parts
}

var namePattern = regexp.MustCompile(`<definedName name="([^"]+)" localSheetId="(\d+)">([^<]*)</definedName>`)

func definedNamesOf(workbook string) map[string]string {
	got := map[string]string{}
	for _, m := range namePattern.FindAllStringSubmatch(workbook, -1) {
		got[m[1]+"/"+m[2]] = m[3]
	}
	return got
}

func TestPrepareXLSX(t *testing.T) {
	in := buildXLSX(t, testWorkbook(""))
	parts := readParts(t, prepareXLSX(in))
	original := readParts(t, in)

	want := map[string]string{
		"_xlnm.Print_Area/0":   "'Data'!$A$1:$D$3",
		"_xlnm.Print_Titles/0": "'Data'!$1:$1",
		"_xlnm.Print_Area/1":   "'Bob''s &amp; co'!$A$1:$C$2",
		"_xlnm.Print_Area/4":   "'Wide'!$A$1:$N$40",
		"_xlnm.Print_Titles/4": "'Wide'!$A:$A,'Wide'!$3:$3",
		"_xlnm.Print_Area/5":   "'Fitted'!$A$1:$A$1",
	}
	got := definedNamesOf(parts["xl/workbook.xml"])
	if len(got) != len(want) {
		t.Errorf("defined names %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	if wb := parts["xl/workbook.xml"]; !strings.Contains(wb, `</sheets><definedNames>`) || !strings.Contains(wb, `</definedNames><calcPr`) {
		t.Errorf("definedNames not placed after sheets:\n%s", wb)
	}

	data := parts["xl/worksheets/sheet1.xml"]
	for _, s := range []string{
		`<sheetPr><tabColor rgb="FF00FF00"/><pageSetUpPr fitToPage="1"/></sheetPr>`,
		`<pageSetup orientation="portrait" fitToWidth="1" fitToHeight="0" paperSize="9" r:id="rId9"/>`,
	} {
		if !strings.Contains(data, s) {
			t.Errorf("Data lacks %s", s)
		}
	}

	wide := parts["xl/worksheets/sheet5.xml"]
	for _, s := range []string{
		`<sheetPr><pageSetUpPr fitToPage="1"/></sheetPr>`,
		`<pageSetup orientation="landscape" fitToWidth="2" fitToHeight="0" pageOrder="overThenDown"/><headerFooter/>`,
	} {
		if !strings.Contains(wide, s) {
			t.Errorf("Wide lacks %s", s)
		}
	}
	if !strings.Contains(parts["xl/worksheets/sheet2.xml"], `<sheetPr><pageSetUpPr fitToPage="1"/></sheetPr><sheetData>`) {
		t.Errorf("sheetPr not added:\n%s", parts["xl/worksheets/sheet2.xml"])
	}

	// The author's fit, the hidden sheet and the chart stay as they were.
	for _, name := range []string{"sheet3", "sheet4", "sheet6"} {
		p := "xl/worksheets/" + name + ".xml"
		if parts[p] != original[p] {
			t.Errorf("%s changed", name)
		}
	}
	if len(parts) != len(original) {
		t.Errorf("%d parts, want %d", len(parts), len(original))
	}
}

func TestPrepareXLSXKeepsAuthorsNames(t *testing.T) {
	existing := `<definedNames><definedName name="_xlnm.Print_Area" localSheetId="0">'Data'!$A$1:$B$2</definedName><definedName name="_xlnm.Print_Titles" localSheetId="4">'Wide'!$1:$1</definedName></definedNames>`
	got := definedNamesOf(readParts(t, prepareXLSX(buildXLSX(t, testWorkbook(existing))))["xl/workbook.xml"])
	if got["_xlnm.Print_Area/0"] != "'Data'!$A$1:$B$2" {
		t.Errorf("author's area changed: %q", got["_xlnm.Print_Area/0"])
	}
	if got["_xlnm.Print_Titles/4"] != "'Wide'!$1:$1" {
		t.Errorf("author's titles changed: %q", got["_xlnm.Print_Titles/4"])
	}
	// The header row lies inside the author's area, and is still repeated.
	if got["_xlnm.Print_Titles/0"] != "'Data'!$1:$1" {
		t.Errorf("Data titles: %q", got["_xlnm.Print_Titles/0"])
	}
}

func TestPrepareXLSXLeavesOthersAlone(t *testing.T) {
	for name, data := range map[string][]byte{
		"not a zip":     []byte("broken"),
		"empty":         nil,
		"workbook-wide": buildXLSX(t, testWorkbook(`<definedNames><definedName name="_xlnm.Print_Area">'Data'!$A$1:$B$2</definedName></definedNames>`)),
	} {
		if out := prepareXLSX(data); !bytes.Equal(out, data) {
			t.Errorf("%s: changed", name)
		}
	}
}

func TestPlanPage(t *testing.T) {
	sheet := func(cols int, width float64) sheetInfo {
		info := sheetInfo{colWidths: map[int]float64{}, hiddenCols: map[int]bool{}, defaultWidth: 8.43, marginsIn: 1.4}
		for c := 1; c <= cols; c++ {
			info.colWidths[c] = width
		}
		return info
	}
	area := func(cols int) cellRange { return cellRange{1, 1, 50, cols} }
	for _, tc := range []struct {
		name   string
		cols   int
		width  float64
		header int
		want   pageSetup
	}{
		{"fits portrait", 5, 10, 1, pageSetup{pagesWide: 1, headerRow: 1}},
		{"nearly fits portrait", 7, 15, 1, pageSetup{pagesWide: 1, headerRow: 1}},
		{"needs landscape", 8, 15, 1, pageSetup{landscape: true, pagesWide: 1, headerRow: 1}},
		{"too wide, a table", 22, 12, 5, pageSetup{landscape: true, pagesWide: 2, headerRow: 5, keyColumn: 1}},
		{"far too wide", 60, 12, 5, pageSetup{landscape: true, pagesWide: 3, headerRow: 5, keyColumn: 1}},
		{"too wide, no table", 22, 12, 0, pageSetup{landscape: true, pagesWide: 1}},
	} {
		got := planPage(sheet(tc.cols, tc.width), area(tc.cols), tc.header)
		got.scale, got.pageHeight = 0, 0
		if got.landscape != tc.want.landscape || got.pagesWide != tc.want.pagesWide ||
			got.headerRow != tc.want.headerRow || got.keyColumn != tc.want.keyColumn {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}

	// A hidden column takes no room, and is never the key.
	info := sheet(22, 12)
	info.hiddenCols[1] = true
	if got := planPage(info, area(22), 5); got.keyColumn != 2 {
		t.Errorf("key column %d, want 2", got.keyColumn)
	}
}

func TestSetFitToPage(t *testing.T) {
	for in, want := range map[string]string{
		`<worksheet x="1"><sheetData/></worksheet>`:                                                 `<worksheet x="1"><sheetPr><pageSetUpPr fitToPage="1"/></sheetPr><sheetData/></worksheet>`,
		`<worksheet><sheetPr codeName="S"/><sheetData/></worksheet>`:                                `<worksheet><sheetPr codeName="S"><pageSetUpPr fitToPage="1"/></sheetPr><sheetData/></worksheet>`,
		`<worksheet><sheetPr><pageSetUpPr fitToPage="0" autoPageBreaks="0"/></sheetPr></worksheet>`: `<worksheet><sheetPr><pageSetUpPr fitToPage="1" autoPageBreaks="0"/></sheetPr></worksheet>`,
		`<worksheet><sheetPr><pageSetUpPr/></sheetPr></worksheet>`:                                  `<worksheet><sheetPr><pageSetUpPr fitToPage="1"/></sheetPr></worksheet>`,
		`<worksheet><sheetPr><outlinePr summaryBelow="0"/></sheetPr><sheetProtection/></worksheet>`: `<worksheet><sheetPr><outlinePr summaryBelow="0"/><pageSetUpPr fitToPage="1"/></sheetPr><sheetProtection/></worksheet>`,
		`<worksheet><sheetProtection sheet="1"/><sheetData/></worksheet>`:                           `<worksheet><sheetPr><pageSetUpPr fitToPage="1"/></sheetPr><sheetProtection sheet="1"/><sheetData/></worksheet>`,
	} {
		got, err := setFitToPage(in)
		if err != nil || got != want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", in, got, err, want)
		}
	}
}

func TestSetPageSetup(t *testing.T) {
	attrs := [][2]string{{"orientation", "landscape"}, {"fitToWidth", "1"}, {"fitToHeight", "0"}}
	for in, want := range map[string]string{
		`<worksheet><sheetData/><pageMargins/></worksheet>`:                                   `<worksheet><sheetData/><pageMargins/><pageSetup orientation="landscape" fitToWidth="1" fitToHeight="0"/></worksheet>`,
		`<worksheet><sheetData/><drawing r:id="x"/><tableParts/></worksheet>`:                 `<worksheet><sheetData/><pageSetup orientation="landscape" fitToWidth="1" fitToHeight="0"/><drawing r:id="x"/><tableParts/></worksheet>`,
		`<worksheet><pageSetup scale="80" orientation="portrait" paperSize="9"/></worksheet>`: `<worksheet><pageSetup orientation="landscape" fitToWidth="1" fitToHeight="0" paperSize="9"/></worksheet>`,
	} {
		got, err := setPageSetup(in, attrs)
		if err != nil || got != want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", in, got, err, want)
		}
	}
}

func TestColumnName(t *testing.T) {
	for n, want := range map[int]string{1: "A", 26: "Z", 27: "AA", 52: "AZ", 703: "AAA", 16384: "XFD"} {
		if got := columnName(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
		if c, _, ok := splitRef(want + "1"); !ok || c != n {
			t.Errorf("splitRef(%s1) = %d", want, c)
		}
	}
}

func TestDrawingExtent(t *testing.T) {
	const drawing = `<xdr:wsDr xmlns:xdr="http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing">
<xdr:twoCellAnchor><xdr:from><xdr:col>1</xdr:col><xdr:colOff>0</xdr:colOff><xdr:row>2</xdr:row><xdr:rowOff>0</xdr:rowOff></xdr:from><xdr:to><xdr:col>4</xdr:col><xdr:colOff>10</xdr:colOff><xdr:row>9</xdr:row><xdr:rowOff>0</xdr:rowOff></xdr:to><xdr:sp/></xdr:twoCellAnchor>
<oneCellAnchor xmlns="http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing"><from><col>0</col><colOff>0</colOff><row>20</row><rowOff>0</rowOff></from><ext cx="2540000" cy="1905000"/><graphicFrame><xfrm><a:ext xmlns:a="x" cx="1" cy="1"/></xfrm></graphicFrame></oneCellAnchor>
</xdr:wsDr>`
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"xl/worksheets/_rels/sheet1.xml.rels": `<Relationships><Relationship Id="rId1" Target="../drawings/drawing1.xml"/></Relationships>`,
		"xl/drawings/drawing1.xml":            drawing,
	} {
		w, _ := zw.Create(name)
		io.WriteString(w, body)
	}
	zw.Close()
	zr, _ := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}

	// Columns of 20 characters are 108.75 points; rows 15 points. The chart
	// from A21 is 200 x 150 points: into column B, down to row 30.
	info := sheetInfo{drawingID: "rId1", colWidths: map[int]float64{1: 20, 2: 20}, hiddenCols: map[int]bool{},
		defaultWidth: 8.43, rowHeights: map[int]float64{}, defaultHeight: 15}
	boxes, err := sheetDrawings(files, "xl/worksheets/sheet1.xml", info)
	want := []drawingBox{
		{firstRow: 3, lastRow: 10, lastCol: 5, height: 120},
		{firstRow: 21, lastRow: 30, lastCol: 2, height: 150},
	}
	if err != nil || len(boxes) != len(want) {
		t.Fatalf("boxes %+v (%v), want %+v", boxes, err, want)
	}
	for i := range want {
		if boxes[i] != want[i] {
			t.Errorf("box %d: %+v, want %+v", i, boxes[i], want[i])
		}
	}

	info.drawingID = "rId9"
	if _, err := sheetDrawings(files, "xl/worksheets/sheet1.xml", info); err == nil {
		t.Error("missing drawing accepted")
	}
}

func TestKeepDrawingsWhole(t *testing.T) {
	// Rows of 15 points; a page holds 400 points at full scale, 380 with
	// the safety margin: rows 1-25 fill the first page.
	info := sheetInfo{rowHeights: map[int]float64{}, defaultHeight: 15}
	area := cellRange{1, 1, 60, 5}
	page := pageSetup{scale: 1, pageHeight: 400}

	// A 150-point chart from row 20 would run past row 25: the page ends
	// after row 19 instead.
	chart := []drawingBox{{firstRow: 20, lastRow: 29, lastCol: 5, height: 150}}
	if got := keepDrawingsWhole(info, area, page, chart); len(got) != 1 || got[0] != 19 {
		t.Errorf("breaks %v, want [19]", got)
	}

	// One that fits above the page end needs no break.
	early := []drawingBox{{firstRow: 5, lastRow: 14, lastCol: 5, height: 150}}
	if got := keepDrawingsWhole(info, area, page, early); len(got) != 0 {
		t.Errorf("breaks %v, want none", got)
	}

	// At half scale a page holds twice the rows: row 20 is well inside it.
	half := page
	half.scale = 0.5
	if got := keepDrawingsWhole(info, area, half, chart); len(got) != 0 {
		t.Errorf("half scale: breaks %v, want none", got)
	}

	// A chart taller than a page is cut wherever it falls.
	tall := []drawingBox{{firstRow: 20, lastRow: 60, lastCol: 5, height: 600}}
	if got := keepDrawingsWhole(info, area, page, tall); len(got) != 0 {
		t.Errorf("tall chart: breaks %v, want none", got)
	}

	// A repeated header takes room on every later page: rows 26 on hold 24
	// rows a page, so the second page ends after row 49 and a chart from
	// row 45 moves on.
	withHeader := page
	withHeader.headerRow = 1
	late := []drawingBox{{firstRow: 45, lastRow: 54, lastCol: 5, height: 150}}
	if got := keepDrawingsWhole(info, area, withHeader, late); len(got) != 1 || got[0] != 44 {
		t.Errorf("with header: breaks %v, want [44]", got)
	}
}

func TestAddRowBreaks(t *testing.T) {
	in := `<worksheet><sheetData/><pageSetup/><headerFooter/><drawing r:id="x"/></worksheet>`
	want := `<worksheet><sheetData/><pageSetup/><headerFooter/><rowBreaks count="2" manualBreakCount="2"><brk id="19" max="16383" man="1"/><brk id="40" max="16383" man="1"/></rowBreaks><drawing r:id="x"/></worksheet>`
	if got, err := addRowBreaks(in, []int{19, 40}); err != nil || got != want {
		t.Errorf("got %s (%v)", got, err)
	}
	if _, err := addRowBreaks(`<worksheet><rowBreaks/></worksheet>`, []int{1}); err == nil {
		t.Error("existing breaks overwritten")
	}
}

func TestInsertDefinedNames(t *testing.T) {
	const name = `<definedName name="x" localSheetId="0">y</definedName>`
	for in, want := range map[string]string{
		`<workbook><sheets/><definedNames /><calcPr/></workbook>`:                                          `<workbook><sheets/><definedNames>` + name + `</definedNames><calcPr/></workbook>`,
		`<workbook><sheets/><definedNames/></workbook>`:                                                    `<workbook><sheets/><definedNames>` + name + `</definedNames></workbook>`,
		`<workbook><sheets/><definedNames><definedName name="a">b</definedName></definedNames></workbook>`: `<workbook><sheets/><definedNames>` + name + `<definedName name="a">b</definedName></definedNames></workbook>`,
		`<workbook><sheets></sheets><calcPr/></workbook>`:                                                  `<workbook><sheets></sheets><definedNames>` + name + `</definedNames><calcPr/></workbook>`,
	} {
		got, err := insertDefinedNames([]byte(in), name)
		if err != nil || string(got) != want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", in, got, err, want)
		}
	}
}

func TestScanSheetMergedCells(t *testing.T) {
	part := []byte(`<worksheet><sheetData>` +
		`<row r="1"><c r="A1" t="inlineStr"><is><t>Title</t></is></c><c r="B1" t="inlineStr"><is><t>Long text</t></is></c></row>` +
		`<row r="3"><c r="A3"><v>1</v></c></row>` +
		`</sheetData><mergeCells count="2"><mergeCell ref="B1:E2"/><mergeCell ref="A10:H12"/></mergeCells></worksheet>`)
	info, err := scanSheet(part)
	if err != nil {
		t.Fatal(err)
	}
	// B1 holds text merged across to E: column E prints. The empty merge
	// at A10 adds nothing.
	if info.lastRow != 3 || info.lastCol != 5 {
		t.Errorf("extent row %d col %d, want row 3 col 5", info.lastRow, info.lastCol)
	}
}
