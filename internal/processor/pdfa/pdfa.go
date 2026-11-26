// Package pdfa rewrites a PDF as PDF/A-2b, the archival profile: everything
// needed to show the document is inside the file (fonts, colour profile),
// and nothing that depends on a program or the outside world is (scripts,
// launch actions, embedded files, external content). The pages look the
// same; nothing is rasterised.
//
// What it fixes: the output intent and its colour profile, the XMP metadata
// and the document information matching it, the header version, scripts and
// other forbidden actions, embedded files, forbidden annotation types and
// flags, transfer functions and halftones, LZW compression, interpolated
// images and alternate images, optional content configuration names.
//
// What it cannot fix it refuses, rather than call a file PDF/A that is not:
// fonts that are not embedded (ErrFonts), CMYK colour without a CMYK profile
// in the file, and RGB and CMYK colour together (ErrUnsupported).
//
// Form fields that leave their appearance to the viewer are expected to
// have been given one already (qpdf); annotations still without one are
// dropped, since PDF/A requires it.
package pdfa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/filter"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

var (
	// ErrFonts means the document uses fonts it does not carry.
	ErrFonts = errors.New("the PDF uses fonts it does not embed")
	// ErrUnsupported means the document holds something else PDF/A
	// forbids that cannot be fixed without changing how it looks.
	ErrUnsupported = errors.New("the PDF cannot be made PDF/A")
)

// Actions PDF/A-2 forbids (ISO 19005-2, 6.5.1).
var forbiddenActions = []string{
	"Launch", "Sound", "Movie", "ResetForm", "ImportData", "Hide",
	"SetOCGState", "Rendition", "Trans", "GoTo3DView", "JavaScript", "RichMediaExecute",
}

// The named actions PDF/A-2 allows.
var allowedNamed = []string{"NextPage", "PrevPage", "FirstPage", "LastPage"}

// Annotation types defined by ISO 32000-1 that PDF/A-2 still allows.
// FileAttachment is allowed only for PDF/A attachments, and attachments are
// removed, so it is not among them.
var allowedAnnots = []string{
	"Text", "Link", "FreeText", "Line", "Square", "Circle", "Polygon", "PolyLine",
	"Highlight", "Underline", "Squiggly", "StrikeOut", "Stamp", "Caret", "Ink",
	"Popup", "Widget", "PrinterMark", "TrapNet", "Watermark", "Redact",
}

// Annotation flags (ISO 32000-1, 12.5.3).
const (
	flagInvisible    = 1 << 0
	flagHidden       = 1 << 1
	flagPrint        = 1 << 2
	flagNoView       = 1 << 5
	flagToggleNoView = 1 << 8
)

// Convert returns pdf as PDF/A-2b. now is when it is made, for the metadata.
func Convert(ctx context.Context, pdf []byte, now time.Time) ([]byte, error) {
	conf := model.NewStatelessConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	conf.Offline = true
	pctx, err := api.ReadAndValidate(ctx, bytes.NewReader(pdf), conf)
	if err != nil {
		return nil, fmt.Errorf("read PDF: %w", err)
	}
	if pctx.Encrypt != nil {
		return nil, errors.New("the PDF is still encrypted")
	}

	c := &converter{x: pctx.XRefTable}
	if err := c.sweep(); err != nil {
		return nil, err
	}
	if len(c.unembedded) > 0 {
		names := c.unembedded
		if len(names) > 5 {
			names = append(names[:5:5], "…")
		}
		return nil, fmt.Errorf("%w: %s", ErrFonts, strings.Join(names, ", "))
	}
	if err := c.scanContent(ctx); err != nil {
		return nil, err
	}
	intent, err := c.outputIntent()
	if err != nil {
		return nil, err
	}
	if err := c.annotations(ctx); err != nil {
		return nil, err
	}
	if err := c.catalog(intent, now); err != nil {
		return nil, err
	}

	// The document information is the one written below, mirrored in the
	// XMP; pdfcpu must not stamp its own producer and dates over it.
	pctx.Configuration.PreserveInfoDict = true
	v := model.V17
	pctx.HeaderVersion, pctx.RootVersion = &v, nil

	var out bytes.Buffer
	if err := api.WriteContext(ctx, pctx, &out); err != nil {
		return nil, fmt.Errorf("write PDF: %w", err)
	}
	return out.Bytes(), nil
}

type converter struct {
	x          *model.XRefTable
	unembedded []string
	rgb, cmyk  bool
	// widgets counts the form field widgets left after the annotations are
	// cleaned; with none, the form itself goes.
	widgets int
	// profileN is the number of components of the output intent's profile.
	profileN int
}

// sweep visits every object once, fixing what can be fixed in place and
// noting fonts and device colour spaces.
func (c *converter) sweep() error {
	for nr, e := range c.x.Table {
		if nr == 0 || e == nil || e.Free {
			continue
		}
		switch o := e.Object.(type) {
		case types.Dict:
			c.dict(o, "")
		case types.Array:
			c.array(o)
		case types.StreamDict:
			sd, err := c.stream(o)
			if err != nil {
				return fmt.Errorf("object %d: %w", nr, err)
			}
			e.Object = sd
		}
	}
	return nil
}

func (c *converter) value(o types.Object, key string) {
	switch v := o.(type) {
	case types.Dict:
		c.dict(v, key)
	case types.Array:
		c.array(v)
	case types.Name:
		// The Alternate of an ICC-based colour space is a fallback for
		// readers without colour management, not a use of the device space.
		if key == "Alternate" {
			return
		}
		switch v {
		case "DeviceRGB":
			c.rgb = true
		case "DeviceCMYK":
			c.cmyk = true
		}
	}
}

func (c *converter) array(a types.Array) {
	for _, o := range a {
		c.value(o, "")
	}
}

func (c *converter) dict(d types.Dict, _ string) {
	typ, sub := name(d, "Type"), name(d, "Subtype")

	delete(d, "AA")
	if typ != "Catalog" {
		delete(d, "Metadata")
	}
	if typ == "ExtGState" || typ == "" {
		for _, k := range []string{"TR", "TR2", "HT", "HTP", "HTO"} {
			delete(d, k)
		}
	}
	if typ == "Filespec" || d["EF"] != nil {
		delete(d, "EF")
		delete(d, "RF")
	}
	for _, k := range []string{"A", "OpenAction", "Next"} {
		if o, ok := d[k]; ok && c.forbiddenAction(o) {
			delete(d, k)
		}
	}
	if typ == "Font" || d["BaseFont"] != nil {
		c.font(d, sub)
	}

	for k, o := range d {
		c.value(o, k)
	}
}

// forbiddenAction reports whether o is an action (or a chain of them, for
// Next) PDF/A forbids. A destination is not an action and passes.
func (c *converter) forbiddenAction(o types.Object) bool {
	o, err := c.x.Dereference(o)
	if err != nil {
		return true
	}
	switch v := o.(type) {
	case types.Dict:
		s := name(v, "S")
		if slices.Contains(forbiddenActions, s) {
			return true
		}
		if s == "Named" && !slices.Contains(allowedNamed, name(v, "N")) {
			return true
		}
	case types.Array:
		// An array of actions under Next; an OpenAction array is a
		// destination, whose elements are a page and numbers.
		for _, e := range v {
			if d, err := c.x.DereferenceDict(e); err == nil && d != nil && d["S"] != nil && c.forbiddenAction(d) {
				return true
			}
		}
	}
	return false
}

// font notes a font that is drawn with but not embedded. A Type0 font is
// embedded through its descendant, which is a font dictionary of its own; a
// Type3 font is drawn by content streams in the file.
func (c *converter) font(d types.Dict, sub string) {
	switch sub {
	case "Type1", "MMType1", "TrueType", "CIDFontType0", "CIDFontType2":
	default:
		return
	}
	fd, err := c.x.DereferenceDict(d["FontDescriptor"])
	if err == nil && fd != nil && (fd["FontFile"] != nil || fd["FontFile2"] != nil || fd["FontFile3"] != nil) {
		// A TrueType CIDFont without a map uses CIDs as glyph indices;
		// PDF/A wants that said (6.2.11.3.2), and saying it changes nothing.
		if sub == "CIDFontType2" && d["CIDToGIDMap"] == nil {
			d["CIDToGIDMap"] = types.Name("Identity")
		}
		return
	}
	base := name(d, "BaseFont")
	if base == "" {
		base = "?"
	}
	if !slices.Contains(c.unembedded, base) {
		c.unembedded = append(c.unembedded, base)
	}
}

func (c *converter) stream(sd types.StreamDict) (types.StreamDict, error) {
	for _, k := range []string{"F", "FFilter", "FDecodeParms"} {
		if sd.Dict[k] != nil {
			return sd, fmt.Errorf("%w: a stream lives in an external file", ErrUnsupported)
		}
	}
	switch name(sd.Dict, "Subtype") {
	case "Image":
		delete(sd.Dict, "Alternates")
		delete(sd.Dict, "OPI")
		delete(sd.Dict, "Interpolate")
	case "Form":
		if name(sd.Dict, "Subtype2") == "PS" {
			return sd, fmt.Errorf("%w: it holds PostScript", ErrUnsupported)
		}
		delete(sd.Dict, "OPI")
		delete(sd.Dict, "Ref")
	case "PS":
		return sd, fmt.Errorf("%w: it holds PostScript", ErrUnsupported)
	}

	if usesLZW(sd) {
		if err := sd.Decode(); err != nil {
			return sd, fmt.Errorf("%w: an LZW stream does not decode: %w", ErrUnsupported, err)
		}
		delete(sd.Dict, "DecodeParms")
		sd.Dict["Filter"] = types.Name(filter.Flate)
		sd.FilterPipeline = []types.PDFFilter{{Name: filter.Flate}}
		if err := sd.Encode(); err != nil {
			return sd, err
		}
	}

	c.dict(sd.Dict, "")
	return sd, nil
}

func usesLZW(sd types.StreamDict) bool {
	for _, f := range sd.FilterPipeline {
		if f.Name == filter.LZW {
			return true
		}
	}
	return false
}

// scanContent looks for device colour set directly in content: the page
// contents, form XObjects (annotation appearances among them) and tiling
// patterns. Colour spaces named in resources were seen by sweep.
func (c *converter) scanContent(ctx context.Context) error {
	for nr := 1; nr <= c.x.PageCount; nr++ {
		d, _, _, err := c.x.PageDict(ctx, nr, false)
		if err != nil {
			return fmt.Errorf("page %d: %w", nr, err)
		}
		content, err := c.x.PageContent(d, nr)
		if err != nil && !errors.Is(err, model.ErrNoContent) {
			return fmt.Errorf("page %d content: %w", nr, err)
		}
		c.ops(content)
	}
	for _, e := range c.x.Table {
		if e == nil || e.Free {
			continue
		}
		sd, ok := e.Object.(types.StreamDict)
		if !ok {
			continue
		}
		if name(sd.Dict, "Subtype") != "Form" {
			if pt, ok := sd.Dict["PatternType"].(types.Integer); !ok || pt != 1 {
				continue
			}
		}
		if err := sd.Decode(); err != nil {
			continue // not a stream any reader could draw either
		}
		c.ops(sd.Content)
	}
	return nil
}

// ops marks device colour used by content operators: k/K and rg/RG set CMYK
// and RGB colour, and inline images name their colour space, abbreviated or
// not. It is a tokenizer, not a parser, and errs on the side of seeing a use
// that is not there.
func (c *converter) ops(b []byte) {
	isSpace := func(ch byte) bool {
		return ch == ' ' || ch == '\n' || ch == '\r' || ch == '\t' || ch == '\f' || ch == 0
	}
	isDelim := func(ch byte) bool { return strings.IndexByte("()<>[]{}/%", ch) >= 0 }
	for i := 0; i < len(b); {
		ch := b[i]
		switch {
		case isSpace(ch):
			i++
		case ch == '%':
			for i < len(b) && b[i] != '\n' && b[i] != '\r' {
				i++
			}
		case ch == '(':
			depth := 0
			for ; i < len(b); i++ {
				if b[i] == '\\' {
					i++
					continue
				}
				if b[i] == '(' {
					depth++
				} else if b[i] == ')' {
					depth--
					if depth == 0 {
						i++
						break
					}
				}
			}
		case ch == '/':
			j := i + 1
			for j < len(b) && !isSpace(b[j]) && !isDelim(b[j]) {
				j++
			}
			switch string(b[i+1 : j]) {
			case "DeviceRGB", "RGB":
				c.rgb = true
			case "DeviceCMYK", "CMYK":
				c.cmyk = true
			}
			i = j
		case isDelim(ch):
			i++
		default:
			j := i
			for j < len(b) && !isSpace(b[j]) && !isDelim(b[j]) {
				j++
			}
			switch string(b[i:j]) {
			case "rg", "RG":
				c.rgb = true
			case "k", "K":
				c.cmyk = true
			case "ID":
				// Inline image data: binary up to the EI that ends it.
				end := bytes.Index(b[j:], []byte("EI"))
				for end >= 0 {
					at := j + end
					if at > 0 && isSpace(b[at-1]) && (at+2 == len(b) || isSpace(b[at+2])) {
						break
					}
					next := bytes.Index(b[at+2:], []byte("EI"))
					if next < 0 {
						end = -1
						break
					}
					end += 2 + next
				}
				if end < 0 {
					return
				}
				j += end + 2
			}
			i = j
		}
	}
}

// outputIntent picks the profile the PDF/A output intent points to: a
// profile already in the file when it fits the colour used, else sRGB.
func (c *converter) outputIntent() (types.Dict, error) {
	if c.rgb && c.cmyk {
		return nil, fmt.Errorf("%w: it mixes RGB and CMYK colour", ErrUnsupported)
	}
	root, err := c.x.Catalog()
	if err != nil {
		return nil, err
	}

	var found types.Dict
	var foundN int
	if intents, err := c.x.DereferenceArray(root["OutputIntents"]); err == nil {
		for _, o := range intents {
			d, err := c.x.DereferenceDict(o)
			if err != nil || d == nil {
				continue
			}
			sd, _, err := c.x.DereferenceStreamDict(d["DestOutputProfile"])
			if err != nil || sd == nil {
				continue
			}
			n, ok := sd.Dict["N"].(types.Integer)
			if !ok || (n != 3 && n != 4) {
				continue
			}
			found, foundN = d, int(n)
			break
		}
	}

	if c.cmyk && foundN != 4 {
		return nil, fmt.Errorf("%w: it uses CMYK colour without a CMYK profile", ErrUnsupported)
	}
	intent := types.Dict{
		"Type": types.Name("OutputIntent"),
		"S":    types.Name("GTS_PDFA1"),
	}
	// Only CMYK, or only RGB, or neither (grey) with whichever profile the
	// file has; an RGB document cannot keep a CMYK one.
	if found != nil && !(c.rgb && foundN == 4) {
		intent["DestOutputProfile"] = found["DestOutputProfile"]
		id := found["OutputConditionIdentifier"]
		if id == nil {
			id = types.StringLiteral("Custom")
		}
		intent["OutputConditionIdentifier"] = id
		if info := found["Info"]; info != nil {
			intent["Info"] = info
		}
		c.profileN = foundN
		return intent, nil
	}

	profile := types.StreamDict{Dict: types.NewDict(), Content: srgbProfile,
		FilterPipeline: []types.PDFFilter{{Name: filter.Flate}}}
	profile.InsertName("Filter", filter.Flate)
	profile.InsertInt("N", 3)
	if err := profile.Encode(); err != nil {
		return nil, err
	}
	ref, err := c.x.IndRefForNewObject(profile)
	if err != nil {
		return nil, err
	}
	intent["DestOutputProfile"] = *ref
	intent["OutputConditionIdentifier"] = types.StringLiteral(srgbName)
	intent["Info"] = types.StringLiteral(srgbName)
	c.profileN = 3
	return intent, nil
}

// annotations cleans every page's annotations and the page itself.
func (c *converter) annotations(ctx context.Context) error {
	for nr := 1; nr <= c.x.PageCount; nr++ {
		page, _, _, err := c.x.PageDict(ctx, nr, false)
		if err != nil {
			return fmt.Errorf("page %d: %w", nr, err)
		}
		delete(page, "PresSteps")
		annots, err := c.x.DereferenceArray(page["Annots"])
		if err != nil || annots == nil {
			continue
		}
		kept := types.Array{}
		dropped := map[types.IndirectRef]bool{}
		var popups []types.Object
		for _, o := range annots {
			a, err := c.x.DereferenceDict(o)
			if err != nil || a == nil {
				continue
			}
			sub := name(a, "Subtype")
			keep := slices.Contains(allowedAnnots, sub)
			if keep && sub != "Popup" && sub != "Link" {
				ap, err := c.x.DereferenceDict(a["AP"])
				if err != nil || ap == nil || ap["N"] == nil {
					keep = false
				} else {
					delete(ap, "D")
					delete(ap, "R")
				}
			}
			if !keep {
				if ref, ok := o.(types.IndirectRef); ok {
					dropped[ref] = true
				}
				continue
			}
			if sub == "Popup" {
				popups = append(popups, o)
				continue
			}
			if sub != "Popup" {
				f, _ := a["F"].(types.Integer)
				a["F"] = types.Integer((int(f) | flagPrint) &^ (flagInvisible | flagHidden | flagNoView | flagToggleNoView))
			}
			if c.profileN != 3 {
				delete(a, "C")
				delete(a, "IC")
			}
			if sub == "Widget" {
				c.widgets++
			}
			kept = append(kept, o)
		}
		// A comment's pop-up goes with it.
		for _, o := range popups {
			a, _ := c.x.DereferenceDict(o)
			if parent, ok := a["Parent"].(types.IndirectRef); ok && dropped[parent] {
				continue
			}
			kept = append(kept, o)
		}
		if len(kept) == 0 {
			delete(page, "Annots")
		} else {
			page["Annots"] = kept
		}
	}
	return nil
}

// catalog fixes the document catalog and writes the output intent, the
// metadata and the document information.
func (c *converter) catalog(intent types.Dict, now time.Time) error {
	root, err := c.x.Catalog()
	if err != nil {
		return err
	}
	for _, k := range []string{"AA", "Perms", "Requirements", "NeedsRendering", "Collection", "Version", "Metadata"} {
		delete(root, k)
	}
	if names, err := c.x.DereferenceDict(root["Names"]); err == nil && names != nil {
		for _, k := range []string{"JavaScript", "EmbeddedFiles", "AlternatePresentations"} {
			delete(names, k)
		}
	}
	if form, err := c.x.DereferenceDict(root["AcroForm"]); err == nil && form != nil {
		delete(form, "NeedAppearances")
		delete(form, "XFA")
		if c.widgets == 0 {
			delete(root, "AcroForm")
		}
	}
	if oc, err := c.x.DereferenceDict(root["OCProperties"]); err == nil && oc != nil {
		fix := func(o types.Object, fallback string) {
			d, err := c.x.DereferenceDict(o)
			if err != nil || d == nil {
				return
			}
			delete(d, "AS")
			if d["Name"] == nil {
				d["Name"] = types.StringLiteral(fallback)
			}
		}
		fix(oc["D"], "Default")
		if configs, err := c.x.DereferenceArray(oc["Configs"]); err == nil {
			for i, o := range configs {
				fix(o, fmt.Sprintf("Configuration %d", i+1))
			}
		}
	}

	ref, err := c.x.IndRefForNewObject(intent)
	if err != nil {
		return err
	}
	root["OutputIntents"] = types.Array{*ref}

	info := docInfo{
		Title: c.x.Title, Author: c.x.Author, Subject: c.x.Subject, Keywords: c.x.Keywords,
		Creator: c.x.Creator, Producer: c.x.Producer, Created: now, Modified: now.UTC(),
	}
	if info.Producer == "" {
		info.Producer = "filecosystem"
	}
	if t, ok := types.DateTime(c.x.CreationDate, true); ok {
		info.Created = t
	}
	info.Created = info.Created.UTC()

	meta := types.StreamDict{Dict: types.NewDict(), Content: info.xmp()}
	meta.InsertName("Type", "Metadata")
	meta.InsertName("Subtype", "XML")
	if err := meta.Encode(); err != nil {
		return err
	}
	mref, err := c.x.IndRefForNewObject(meta)
	if err != nil {
		return err
	}
	root["Metadata"] = *mref

	iref, err := c.x.IndRefForNewObject(info.dict())
	if err != nil {
		return err
	}
	c.x.Info = iref
	return nil
}

// docInfo is the document information, written twice: in the information
// dictionary and, identically, in the XMP metadata, as PDF/A requires.
type docInfo struct {
	Title, Author, Subject, Keywords, Creator, Producer string
	Created, Modified                                   time.Time
}

func (i docInfo) dict() types.Dict {
	d := types.NewDict()
	set := func(k, v string) {
		if v != "" {
			d[k] = textString(v)
		}
	}
	set("Title", i.Title)
	set("Author", i.Author)
	set("Subject", i.Subject)
	set("Keywords", i.Keywords)
	set("Creator", i.Creator)
	set("Producer", i.Producer)
	d["CreationDate"] = types.StringLiteral(types.DateString(i.Created))
	d["ModDate"] = types.StringLiteral(types.DateString(i.Modified))
	return d
}

// textString is a PDF text string: PDFDocEncoding-compatible ASCII as is,
// anything else as UTF-16BE.
func textString(s string) types.StringLiteral {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 || s[i] < 0x20 {
			ascii = false
			break
		}
	}
	raw := s
	if !ascii {
		raw = types.EncodeUTF16String(s)
	}
	esc, err := types.Escape(raw)
	if err != nil {
		return types.StringLiteral("")
	}
	return types.StringLiteral(*esc)
}

func (i docInfo) xmp() []byte {
	x := func(s string) string { return html.EscapeString(s) }
	date := func(t time.Time) string { return t.Format("2006-01-02T15:04:05-07:00") }
	var b strings.Builder
	b.WriteString("<?xpacket begin=\"\xef\xbb\xbf\" id=\"W5M0MpCehiHzreSzNTczkc9d\"?>\n")
	b.WriteString(`<x:xmpmeta xmlns:x="adobe:ns:meta/">` + "\n")
	b.WriteString(` <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` + "\n")
	b.WriteString(`  <rdf:Description rdf:about="" xmlns:pdfaid="http://www.aiim.org/pdfa/ns/id/">` + "\n")
	b.WriteString("   <pdfaid:part>2</pdfaid:part>\n   <pdfaid:conformance>B</pdfaid:conformance>\n")
	b.WriteString("  </rdf:Description>\n")

	b.WriteString(`  <rdf:Description rdf:about="" xmlns:dc="http://purl.org/dc/elements/1.1/">` + "\n")
	b.WriteString("   <dc:format>application/pdf</dc:format>\n")
	if i.Title != "" {
		b.WriteString(`   <dc:title><rdf:Alt><rdf:li xml:lang="x-default">` + x(i.Title) + "</rdf:li></rdf:Alt></dc:title>\n")
	}
	if i.Author != "" {
		b.WriteString("   <dc:creator><rdf:Seq><rdf:li>" + x(i.Author) + "</rdf:li></rdf:Seq></dc:creator>\n")
	}
	if i.Subject != "" {
		b.WriteString(`   <dc:description><rdf:Alt><rdf:li xml:lang="x-default">` + x(i.Subject) + "</rdf:li></rdf:Alt></dc:description>\n")
	}
	b.WriteString("  </rdf:Description>\n")

	b.WriteString(`  <rdf:Description rdf:about="" xmlns:xmp="http://ns.adobe.com/xap/1.0/">` + "\n")
	b.WriteString("   <xmp:CreateDate>" + date(i.Created) + "</xmp:CreateDate>\n")
	b.WriteString("   <xmp:ModifyDate>" + date(i.Modified) + "</xmp:ModifyDate>\n")
	b.WriteString("   <xmp:MetadataDate>" + date(i.Modified) + "</xmp:MetadataDate>\n")
	if i.Creator != "" {
		b.WriteString("   <xmp:CreatorTool>" + x(i.Creator) + "</xmp:CreatorTool>\n")
	}
	b.WriteString("  </rdf:Description>\n")

	b.WriteString(`  <rdf:Description rdf:about="" xmlns:pdf="http://ns.adobe.com/pdf/1.3/">` + "\n")
	b.WriteString("   <pdf:Producer>" + x(i.Producer) + "</pdf:Producer>\n")
	if i.Keywords != "" {
		b.WriteString("   <pdf:Keywords>" + x(i.Keywords) + "</pdf:Keywords>\n")
	}
	b.WriteString("  </rdf:Description>\n")
	b.WriteString(" </rdf:RDF>\n</x:xmpmeta>\n")
	// Room to edit the packet in place, as XMP writers leave.
	for range 20 {
		b.WriteString(strings.Repeat(" ", 99) + "\n")
	}
	b.WriteString(`<?xpacket end="w"?>`)
	return []byte(b.String())
}

func name(d types.Dict, key string) string {
	if n, ok := d[key].(types.Name); ok {
		return string(n)
	}
	return ""
}
