// Package contracts holds the message schema shared between the API and the
// workers. Both repositories keep a byte-identical copy of this file; changing
// one without the other breaks the queue protocol.
package contracts

import (
	"strings"
	"time"
)

const (
	ExchangeJobs   = "filecosystem.jobs"
	ExchangeEvents = "filecosystem.events"

	QueueImageJobs    = "image.jobs"
	QueueDocumentJobs = "document.jobs"
	QueueAudioJobs    = "audio.jobs"
	QueueJobResults   = "job.results"

	RoutingKeyImage     = "job.image"
	RoutingKeyDocument  = "job.document"
	RoutingKeyAudio     = "job.audio"
	RoutingKeyJobResult = "job.result"
)

// RoutingKey is where a job of this kind is published, or "" for a family no
// worker consumes yet.
func RoutingKey(kind Kind) string {
	switch kind {
	case KindImage:
		return RoutingKeyImage
	case KindDocument:
		return RoutingKeyDocument
	case KindAudio:
		return RoutingKeyAudio
	}
	return ""
}

// Kind is the file family a job belongs to. Image, document and audio are
// implemented; video is reserved so the routing scheme does not have to
// change later.
type Kind string

const (
	KindImage    Kind = "image"
	KindVideo    Kind = "video"
	KindAudio    Kind = "audio"
	KindDocument Kind = "document"
)

// FileStatus tracks an upload through the direct-to-S3 handshake. The API hands
// out a presigned URL (pending) and the client reports that it uploaded the
// bytes (ready). Nothing inspects what actually landed in the bucket, so ready
// means the client said so and nothing more.
type FileStatus string

const (
	FileStatusPending FileStatus = "pending"
	FileStatusReady   FileStatus = "ready"
)

// inputMime describes one content type the platform accepts.
type inputMime struct {
	kind Kind
	ext  string
}

// inputMimes is the single source of truth for what may be uploaded. The API
// consults it when handing out an upload URL, taking the client at its word;
// nothing checks the bytes that actually arrive, so a mislabelled upload is only
// caught when a worker fails to decode it.
var inputMimes = map[string]inputMime{
	"image/jpeg": {KindImage, ".jpg"},
	"image/png":  {KindImage, ".png"},
	"image/webp": {KindImage, ".webp"},
	"image/gif":  {KindImage, ".gif"},
	"image/bmp":  {KindImage, ".bmp"},
	"image/tiff": {KindImage, ".tiff"},
	"image/avif": {KindImage, ".avif"},
	"image/heic": {KindImage, ".heic"},
	"image/heif": {KindImage, ".heif"},

	"application/pdf": {KindDocument, ".pdf"},

	// Audio. Browsers and systems disagree on the names, so the common
	// aliases are all here; ffmpeg reads the bytes, not the name.
	"audio/mpeg":     {KindAudio, ".mp3"},
	"audio/mp3":      {KindAudio, ".mp3"},
	"audio/wav":      {KindAudio, ".wav"},
	"audio/x-wav":    {KindAudio, ".wav"},
	"audio/wave":     {KindAudio, ".wav"},
	"audio/vnd.wave": {KindAudio, ".wav"},
	"audio/mp4":      {KindAudio, ".m4a"},
	"audio/x-m4a":    {KindAudio, ".m4a"},
	"audio/m4a":      {KindAudio, ".m4a"},
	"audio/aac":      {KindAudio, ".aac"},
	"audio/x-aac":    {KindAudio, ".aac"},
	"audio/ogg":      {KindAudio, ".ogg"},
	"audio/opus":     {KindAudio, ".opus"},
	"audio/flac":     {KindAudio, ".flac"},
	"audio/x-flac":   {KindAudio, ".flac"},
	"audio/webm":     {KindAudio, ".webm"},
	"audio/aiff":     {KindAudio, ".aiff"},
	"audio/x-aiff":   {KindAudio, ".aiff"},
	"audio/x-ms-wma": {KindAudio, ".wma"},
}

// officeMimes are the office documents a worker converts to PDF before
// anything else, so to the editor they are PDFs like any other. They are
// documents to the rest of the platform.
var officeMimes = map[string]string{
	"application/msword": ".doc",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
	"application/vnd.oasis.opendocument.text":                                 ".odt",
	"application/rtf":          ".rtf",
	"text/rtf":                 ".rtf",
	"application/vnd.ms-excel": ".xls",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.oasis.opendocument.spreadsheet":                            ".ods",
	"application/vnd.ms-powerpoint":                                             ".ppt",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
	"application/vnd.oasis.opendocument.presentation":                           ".odp",
	// A web page is printed by Chromium rather than LibreOffice, but to the
	// rest of the platform it is the same: a file turned into a PDF first.
	"text/html": ".html",
}

func init() {
	for mime, ext := range officeMimes {
		inputMimes[mime] = inputMime{KindDocument, ext}
	}
}

// InputMime resolves a content type to the family that handles it and the
// extension its storage key should carry. It reports false for anything the
// platform does not accept as an upload.
func InputMime(mime string) (kind Kind, ext string, ok bool) {
	entry, ok := inputMimes[normalizeMime(mime)]
	if !ok {
		return "", "", false
	}
	return entry.kind, entry.ext, true
}

// IsOffice reports whether a content type is an office document (or a web
// page) a worker converts to PDF.
func IsOffice(mime string) bool {
	_, ok := officeMimes[normalizeMime(mime)]
	return ok
}

// normalizeMime drops any parameters (charset and friends) and folds case, so a
// declared "image/jpeg; charset=utf-8" matches the table.
func normalizeMime(mime string) string {
	if idx := strings.IndexByte(mime, ';'); idx >= 0 {
		mime = mime[:idx]
	}
	return strings.ToLower(strings.TrimSpace(mime))
}

// Operation is what a job asks the worker to do.
type Operation string

const (
	// OpSource opens an upload: the worker reads the original, works out how
	// it was encoded, and stores the lossless intermediate and the preview
	// every later version starts from. Its result is the original itself.
	OpSource Operation = "source"
	// OpEdit makes one version from its parent's intermediate: it applies at
	// most one step, then encodes the result with the version's settings.
	OpEdit Operation = "edit"
)

// Status is the lifecycle state of a job.
type Status string

const (
	StatusQueued     Status = "queued"
	StatusProcessing Status = "processing"
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
)

// StepOp is one edit.
type StepOp string

const (
	StepResize    StepOp = "resize"
	StepCrop      StepOp = "crop"
	StepRotate    StepOp = "rotate"
	StepFlip      StepOp = "flip"
	StepPixelate  StepOp = "pixelate"
	StepGrayscale StepOp = "grayscale"
)

// ImageStep is one edit, in the pixels of the version it is applied to (one
// frame, for an animation: every frame gets the same edit). Which fields
// apply depends on Op:
//
//	resize     Width, Height (exact output size)
//	crop       X, Y, Width, Height
//	rotate     Degrees (clockwise); Expand grows the canvas to fit the
//	           rotated image instead of cutting the corners; Fill "white"
//	           paints the uncovered corners, otherwise they stay transparent
//	flip       Axis "horizontal" or "vertical"
//	pixelate   Block (size of one block); X, Y, Width, Height limit it to an
//	           area, and a zero Width means the whole image
//	grayscale  Mode "gray" (Rec. 601 luma) or "bw" (luma >= Threshold is white)
type ImageStep struct {
	Op        StepOp  `json:"op" bson:"op"`
	X         int     `json:"x,omitempty" bson:"x,omitempty"`
	Y         int     `json:"y,omitempty" bson:"y,omitempty"`
	Width     int     `json:"width,omitempty" bson:"width,omitempty"`
	Height    int     `json:"height,omitempty" bson:"height,omitempty"`
	Degrees   float64 `json:"degrees,omitempty" bson:"degrees,omitempty"`
	Expand    bool    `json:"expand,omitempty" bson:"expand,omitempty"`
	Fill      string  `json:"fill,omitempty" bson:"fill,omitempty"`
	Axis      string  `json:"axis,omitempty" bson:"axis,omitempty"`
	Block     int     `json:"block,omitempty" bson:"block,omitempty"`
	Mode      string  `json:"mode,omitempty" bson:"mode,omitempty"`
	Threshold int     `json:"threshold,omitempty" bson:"threshold,omitempty"`
}

// Output formats the workers can encode. Keeping the list here means the API
// can reject an impossible request before it ever reaches the queue.
const (
	FormatJPEG = "jpeg"
	FormatPNG  = "png"
	FormatWebP = "webp"
	FormatGIF  = "gif"
	FormatTIFF = "tiff"
	FormatAVIF = "avif"
	FormatHEIC = "heic"
)

// FormatInfo resolves a target format name to its canonical extension and MIME
// type. It reports false for formats the workers cannot encode.
func FormatInfo(format string) (ext, mime string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case FormatJPEG, "jpg":
		return ".jpg", "image/jpeg", true
	case FormatPNG:
		return ".png", "image/png", true
	case FormatWebP:
		return ".webp", "image/webp", true
	case FormatGIF:
		return ".gif", "image/gif", true
	case FormatTIFF, "tif":
		return ".tiff", "image/tiff", true
	case FormatAVIF:
		return ".avif", "image/avif", true
	case FormatHEIC, "heif":
		return ".heic", "image/heic", true
	}
	return "", "", false
}

// CanonicalFormat folds an alias ("jpg", "tif", "heif") to the name used
// everywhere else, or returns "" for a format no worker can write.
func CanonicalFormat(format string) string {
	_, mime, ok := FormatInfo(format)
	if !ok {
		return ""
	}
	return FormatFromMime(mime)
}

// FormatFromMime is the inverse of FormatInfo, used when a job keeps the
// source format. It returns "" for inputs no worker can write (BMP).
func FormatFromMime(mime string) string {
	switch normalizeMime(mime) {
	case "image/jpeg":
		return FormatJPEG
	case "image/png":
		return FormatPNG
	case "image/webp":
		return FormatWebP
	case "image/gif":
		return FormatGIF
	case "image/tiff":
		return FormatTIFF
	case "image/avif":
		return FormatAVIF
	case "image/heic", "image/heif":
		return FormatHEIC
	}
	return ""
}

// HasQuality reports whether a format has a lossy quality setting.
func HasQuality(format string) bool {
	switch format {
	case FormatJPEG, FormatWebP, FormatAVIF, FormatHEIC:
		return true
	}
	return false
}

// TIFF compressions the workers can write.
var TIFFCompressions = []string{"none", "lzw", "deflate", "packbits", "jpeg", "zstd", "webp"}

// Encode is how a version is written. The source job reads it off the
// original, and every later version inherits its parent's unless the user
// changes it, so an edit never re-encodes a file any differently from how it
// came in. Fields that do not apply to Format are ignored.
type Encode struct {
	Format string `json:"format" bson:"format"`
	// Quality is 1–100 for lossy encodes, and the quantiser's quality for a
	// PNG written with Palette.
	Quality int `json:"quality,omitempty" bson:"quality,omitempty"`
	// Lossless is WebP's VP8L and AVIF/HEIC's lossless mode.
	Lossless bool `json:"lossless,omitempty" bson:"lossless,omitempty"`
	// Subsample is the JPEG chroma subsampling: "on" (4:2:0) or "off" (4:4:4).
	Subsample string `json:"subsample,omitempty" bson:"subsample,omitempty"`
	// Progressive is a progressive JPEG or an interlaced PNG.
	Progressive bool `json:"progressive,omitempty" bson:"progressive,omitempty"`
	// Palette quantises a PNG to at most 256 colours. It is lossy, so it is
	// only ever on because the user asked to compress.
	Palette bool `json:"palette,omitempty" bson:"palette,omitempty"`
	// Compression is the TIFF compression, one of TIFFCompressions.
	Compression string `json:"compression,omitempty" bson:"compression,omitempty"`
	// KeepMetadata carries EXIF, XMP and the ICC profile over.
	KeepMetadata bool `json:"keep_metadata" bson:"keep_metadata"`
	// TargetBytes, when set, makes the encoder search for the highest quality
	// that fits under it. The quality it lands on is reported back.
	TargetBytes int64 `json:"target_bytes,omitempty" bson:"target_bytes,omitempty"`
}

// Animation describes a multi-frame image. The intermediate holds the frames
// stacked top to bottom, and a PNG has nowhere to keep the timing, so it
// travels with the version instead.
type Animation struct {
	Frames int `json:"frames" bson:"frames"`
	// FrameHeight is one frame's height in the stacked intermediate.
	FrameHeight int `json:"frame_height" bson:"frame_height"`
	// Delays is each frame's duration in milliseconds.
	Delays []int `json:"delays,omitempty" bson:"delays,omitempty"`
	// Loop is how many times it plays; 0 is forever.
	Loop int `json:"loop" bson:"loop"`
}

// MaxImagePixels is the most pixels an image may have, all the frames of an
// animation together: a file of a few hundred kilobytes can decode to
// gigabytes. It fits a 200-megapixel phone photo (16320 x 12240).
const MaxImagePixels = 200_000_000

// MaxVersions bounds how many edits one session can hold.
const MaxVersions = 100

// Limits for document sessions. A document is opened from up to
// MaxDocumentInputs files, and no version may have more than MaxDocumentPages
// pages: every page gets its own preview, so the page count is what a job
// costs.
const (
	MaxDocumentInputs = 20
	MaxDocumentPages  = 300
)

// DocStepOp is one document edit.
type DocStepOp string

const (
	// DocOrganize rebuilds the page list: it reorders, drops and rotates
	// pages in one go, which is what deleting, extracting, reordering and
	// rotating all are.
	DocOrganize DocStepOp = "organize"
	// DocInsert puts the pages of other PDFs into the document.
	DocInsert DocStepOp = "insert"
	// DocCompress makes the PDF smaller: it drops what is unused or repeated
	// and re-encodes large images at a lower resolution and quality. The
	// pages stay the same pages, so their previews are kept.
	DocCompress DocStepOp = "compress"
	// DocPageNumbers draws a number onto every page, or every page but the
	// first. The content changes, so every page is rendered again.
	DocPageNumbers DocStepOp = "page_numbers"
	// DocWatermark draws a see-through line of text across every page.
	DocWatermark DocStepOp = "watermark"
	// DocCrop shows only an area of some or all pages, by narrowing their
	// crop box. What is cut off stays in the file, hidden.
	DocCrop DocStepOp = "crop"
	// DocSign draws an image (a hand-drawn or typed signature) onto pages.
	// It is a picture of a signature, not a cryptographic one.
	DocSign DocStepOp = "sign"
	// DocAddImage draws an uploaded picture (a logo, a stamp, a photo)
	// onto pages, the same way DocSign draws a signature.
	DocAddImage DocStepOp = "add_image"
	// DocOCR reads scanned pages and lays an invisible text layer over them,
	// so their words can be searched and copied. The pages look the same, so
	// their previews are kept.
	DocOCR DocStepOp = "ocr"
	// DocFlatten draws form fields and annotations into the page content,
	// so they can no longer be changed. The pages that had any are rendered
	// again.
	DocFlatten DocStepOp = "flatten"

	// The steps below export the document instead of changing it: the
	// version's download is what they make, while its pages and the PDF the
	// next edit starts from stay the parent's.

	// DocSplit cuts the document into several PDFs, delivered as a ZIP.
	DocSplit DocStepOp = "split"
	// DocImages draws pages as images: one image, or a ZIP of several.
	DocImages DocStepOp = "images"
	// DocProtect encrypts the document with a password.
	DocProtect DocStepOp = "protect"
	// DocWord turns the document into an editable Word file (.docx).
	DocWord DocStepOp = "word"
	// DocPDFA rewrites the document as PDF/A-2b, for archiving. Any later
	// edit would break the conformance, so it ends the chain like an export.
	DocPDFA DocStepOp = "pdfa"
)

// Exports reports whether a step exports the document rather than editing it.
func (op DocStepOp) Exports() bool {
	return op == DocSplit || op == DocImages || op == DocProtect || op == DocWord || op == DocPDFA
}

// Limits for exporting pages as images. A page is drawn at DPI, but never
// with a side longer than MaxImageSide pixels, so a poster-sized page stays
// a sane image.
const (
	MinImageDPI  = 72
	MaxImageDPI  = 300
	MaxImageSide = 6000
	// MaxPasswordBytes is the longest password a PDF can carry (AES-256).
	MaxPasswordBytes = 127
)

// How hard a compress step works on the images of a document.
const (
	CompressLight       = "light"
	CompressRecommended = "recommended"
	CompressStrong      = "strong"
)

// Page number and watermark settings. Sizes are steps, not points: the
// worker picks the font size, since a page number and a watermark mean very
// different things by "large".
const (
	MaxStampText = 80
	SizeSmall    = "small"
	SizeMedium   = "medium"
	SizeLarge    = "large"
	MinOpacity   = 0.1
	MaxStart     = 100000
)

// Crop and signature limits. Box sides are fractions of the page.
const (
	MinCropSide  = 0.05
	MinPlaceSide = 0.01
	MaxPlaces    = 200
	// MaxPlaceImages is the most different images one add_image step draws.
	MaxPlaceImages = 10
)

// MaxOCRPages is the most pages an OCR step reads: each takes seconds.
const MaxOCRPages = 50

// MaxWordPages is the most pages a word step converts: a page takes a
// second or more, and a long document's layout rarely survives anyway.
const MaxWordPages = 50

// OCRLanguages are the languages an OCR step can read, by Tesseract's names.
var OCRLanguages = []string{"tur", "eng"}

// Box is an area of a page as a reader sees it, with the page's rotation
// applied: X and Y are its top-left corner, W and H its size, all fractions
// of the page's visible width or height (X 0 is the left edge, Y 0 the top).
type Box struct {
	X float64 `json:"x" bson:"x"`
	Y float64 `json:"y" bson:"y"`
	W float64 `json:"w" bson:"w"`
	H float64 `json:"h" bson:"h"`
}

// Place is where a sign or add_image step draws an image: a page (1-based)
// and a box. Image is which of the step's Files it draws (0-based); a sign
// step has one file, so it is always 0. Places are drawn in order, so a later
// one on the same page lies on top of an earlier one.
type Place struct {
	Page  int `json:"page" bson:"page"`
	Box   Box `json:"box" bson:"box"`
	Image int `json:"image,omitempty" bson:"image,omitempty"`
}

// NumberPositions are where a page number may go: top or bottom, then left,
// centre or right.
var NumberPositions = []string{"tl", "tc", "tr", "bl", "bc", "br"}

// PageRef is one page of an organize step: which page of the parent it is
// (1-based) and how far to turn it clockwise on top of its current rotation.
type PageRef struct {
	Page   int `json:"page" bson:"page"`
	Rotate int `json:"rotate,omitempty" bson:"rotate,omitempty"`
}

// DocumentStep is one edit to a document. Which fields apply depends on Op:
//
//	organize  Pages: the new page list, in order; a parent page left out is
//	          dropped; SameWidth: scale every page to the first one's width
//	insert    Files: the uploads whose pages go in, in order; At: how many of
//	          the parent's pages come before them (0 puts them first);
//	          Password: opens those of the files that are encrypted PDFs
//	split     Cuts: the pages each part but the last ends on, ascending
//	images    Select: the pages to draw (1-based, ascending), all when empty;
//	          Format "jpeg" or "png"; DPI between MinImageDPI and MaxImageDPI
//	protect   Password: the password the PDF will open with
//	compress  Level: CompressLight, CompressRecommended or CompressStrong
//	page_numbers
//	          Text: the template, with {n} for the number and {total} for
//	          the last number; Position: one of NumberPositions; Start: the
//	          first number; SkipFirst: leave the first page unnumbered;
//	          Size: SizeSmall, SizeMedium or SizeLarge
//	watermark Text; Size; Color "#rrggbb"; Opacity between MinOpacity and
//	          1; Diagonal: along the diagonal instead of level
//	crop      Box: the area to keep, at least MinCropSide each way; Select:
//	          the pages to crop (1-based, ascending), all when empty
//	sign      Files: the one image upload to draw; Places: where, at most
//	          MaxPlaces, each box at least MinPlaceSide each way
//	add_image as sign, but Files holds up to MaxPlaceImages different images
//	          and each place says which one it draws
//	ocr       Langs: what the text is written in, from OCRLanguages; Force:
//	          read pages that already have text too
//	word      no fields; the document has at most MaxWordPages pages
//	flatten   no fields
//	pdfa      no fields
type DocumentStep struct {
	Op        DocStepOp `json:"op" bson:"op"`
	Pages     []PageRef `json:"pages,omitempty" bson:"pages,omitempty"`
	SameWidth bool      `json:"same_width,omitempty" bson:"same_width,omitempty"`
	Files     []string  `json:"files,omitempty" bson:"files,omitempty"`
	At        int       `json:"at,omitempty" bson:"at,omitempty"`
	Cuts      []int     `json:"cuts,omitempty" bson:"cuts,omitempty"`
	Select    []int     `json:"select,omitempty" bson:"select,omitempty"`
	Format    string    `json:"format,omitempty" bson:"format,omitempty"`
	DPI       int       `json:"dpi,omitempty" bson:"dpi,omitempty"`
	Level     string    `json:"level,omitempty" bson:"level,omitempty"`

	Text      string  `json:"text,omitempty" bson:"text,omitempty"`
	Position  string  `json:"position,omitempty" bson:"position,omitempty"`
	Start     int     `json:"start,omitempty" bson:"start,omitempty"`
	SkipFirst bool    `json:"skip_first,omitempty" bson:"skip_first,omitempty"`
	Size      string  `json:"size,omitempty" bson:"size,omitempty"`
	Color     string  `json:"color,omitempty" bson:"color,omitempty"`
	Opacity   float64 `json:"opacity,omitempty" bson:"opacity,omitempty"`
	Diagonal  bool    `json:"diagonal,omitempty" bson:"diagonal,omitempty"`

	Box    *Box     `json:"box,omitempty" bson:"box,omitempty"`
	Places []Place  `json:"places,omitempty" bson:"places,omitempty"`
	Langs  []string `json:"langs,omitempty" bson:"langs,omitempty"`
	Force  bool     `json:"force,omitempty" bson:"force,omitempty"`
	// Password travels to the worker in the job message only. It is never
	// written to the database, and never sent back to a client.
	Password string `json:"password,omitempty" bson:"-"`
}

// PageInfo is one page of a document version. The preview is always drawn
// upright, with the page's own rotation taken out, and Rotate is how far it
// must be turned clockwise to show the page as a reader sees it. Width and
// Height are the unrotated page in PDF points. File is the id of the upload
// the page came from, empty when it is not known.
type PageInfo struct {
	PreviewKey string  `json:"preview_key" bson:"preview_key"`
	Width      float64 `json:"width" bson:"width"`
	Height     float64 `json:"height" bson:"height"`
	Rotate     int     `json:"rotate,omitempty" bson:"rotate,omitempty"`
	File       string  `json:"file,omitempty" bson:"file,omitempty"`
}

// Failure codes a worker attaches to a failed result when the cause is the
// file itself, so the user can be told what to do about it.
const (
	FailEncrypted    = "encrypted"
	FailTooManyPages = "too_many_pages"
	FailUnreadable   = "unreadable"
	// FailWrongPassword means a password was given for an encrypted PDF and
	// it does not open it.
	FailWrongPassword = "wrong_password"
	// FailConvert means an office file could not be converted to PDF.
	FailConvert = "convert_failed"
	// FailNothingToRead means OCR found no page without text to read.
	FailNothingToRead = "nothing_to_read"
	// FailWord means the PDF could not be turned into a Word file.
	FailWord = "word_failed"
	// FailNothingToFlatten means a flatten step found no form field or
	// annotation to draw into the pages.
	FailNothingToFlatten = "nothing_to_flatten"
	// FailPDFAFonts means the document uses fonts it does not carry, which
	// PDF/A forbids and the worker cannot supply.
	FailPDFAFonts = "pdfa_fonts"
	// FailPDFA means the document holds something else PDF/A forbids that
	// the worker cannot fix, CMYK colour without a profile for one.
	FailPDFA = "pdfa_failed"
)

// ---------- Audio -----------------------------------------------------------

// Audio formats the workers can write.
const (
	AudioMP3  = "mp3"
	AudioWAV  = "wav"
	AudioM4A  = "m4a"
	AudioOGG  = "ogg"
	AudioOpus = "opus"
	AudioFLAC = "flac"
)

// AudioFormats are the formats an audio version can be written in.
var AudioFormats = []string{AudioMP3, AudioWAV, AudioM4A, AudioOGG, AudioOpus, AudioFLAC}

// AudioFormatInfo resolves an audio format to its extension and MIME type. It
// reports false for formats the workers cannot write.
func AudioFormatInfo(format string) (ext, mime string, ok bool) {
	switch CanonicalAudioFormat(format) {
	case AudioMP3:
		return ".mp3", "audio/mpeg", true
	case AudioWAV:
		return ".wav", "audio/wav", true
	case AudioM4A:
		return ".m4a", "audio/mp4", true
	case AudioOGG:
		return ".ogg", "audio/ogg", true
	case AudioOpus:
		return ".opus", "audio/ogg", true
	case AudioFLAC:
		return ".flac", "audio/flac", true
	}
	return "", "", false
}

// CanonicalAudioFormat folds an alias ("aac") to its name, or returns "" for
// a format no worker can write.
func CanonicalAudioFormat(format string) string {
	f := strings.ToLower(strings.TrimSpace(format))
	if f == "aac" {
		return AudioM4A
	}
	for _, known := range AudioFormats {
		if f == known {
			return f
		}
	}
	return ""
}

// AudioLossless reports whether a format keeps every sample as it is, and so
// has no bitrate to choose.
func AudioLossless(format string) bool {
	return format == AudioWAV || format == AudioFLAC
}

// AudioBitrates are the bitrates, in kbit/s, a lossy version can be written
// at. Not every format takes all of them: see AudioBitrateOK.
var AudioBitrates = []int{32, 48, 64, 96, 128, 160, 192, 256, 320}

// AudioBitrateOK reports whether a format can be written at a bitrate: 0 for
// a lossless one, one of AudioBitrates for a lossy one. Vorbis needs 64
// kbit/s or more; Opus tops out at 256.
func AudioBitrateOK(format string, kbps int) bool {
	if AudioLossless(format) {
		return kbps == 0
	}
	if !containsInt(AudioBitrates, kbps) {
		return false
	}
	switch format {
	case AudioOGG:
		return kbps >= 64
	case AudioOpus:
		return kbps <= 256
	}
	return true
}

// NearestAudioBitrate is the allowed bitrate closest to kbps for a lossy
// format, used to carry a measured bitrate over to a new encode.
func NearestAudioBitrate(format string, kbps int) int {
	best := 0
	for _, b := range AudioBitrates {
		if !AudioBitrateOK(format, b) {
			continue
		}
		if best == 0 || abs(b-kbps) < abs(best-kbps) {
			best = b
		}
	}
	return best
}

// DefaultAudioBitrate is what a lossy format is written at when nothing else
// says otherwise.
func DefaultAudioBitrate(format string) int {
	switch {
	case AudioLossless(format):
		return 0
	case format == AudioOpus:
		return 128
	}
	return 192
}

// AudioSampleRates are the sample rates a version may be resampled to. Opus
// always runs at 48 kHz, so it ignores the setting.
var AudioSampleRates = []int{22050, 32000, 44100, 48000}

// AudioEncode is how an audio version is written. The source job reads it off
// the original, in a format the workers can write (an AIFF reads as WAV, a
// WMA as MP3), and every later version inherits its parent's unless the user
// changes it.
type AudioEncode struct {
	Format string `json:"format" bson:"format"`
	// Bitrate is in kbit/s, one of AudioBitrates; 0 for a lossless format.
	Bitrate int `json:"bitrate,omitempty" bson:"bitrate,omitempty"`
	// SampleRate resamples to one of AudioSampleRates; 0 keeps the input's.
	SampleRate int `json:"sample_rate,omitempty" bson:"sample_rate,omitempty"`
	// Channels is 1 (mono) or 2 (stereo); 0 keeps the input's.
	Channels int `json:"channels,omitempty" bson:"channels,omitempty"`
}

// AudioInfo is what a worker measured about an audio version.
type AudioInfo struct {
	DurationMs int64  `json:"duration_ms" bson:"duration_ms"`
	SampleRate int    `json:"sample_rate" bson:"sample_rate"`
	Channels   int    `json:"channels" bson:"channels"`
	Codec      string `json:"codec" bson:"codec"`
	// Bitrate is the file's average, in kbit/s.
	Bitrate int `json:"bitrate,omitempty" bson:"bitrate,omitempty"`
	// Peaks is the waveform: AudioPeaks values between 0 and 255, each the
	// loudest sample of an equal slice of the duration.
	Peaks []int `json:"peaks,omitempty" bson:"peaks,omitempty"`
}

// AudioPeaks is how many points a waveform has.
const AudioPeaks = 1200

// Audio limits. A version is at most MaxAudioDurationMs long, and a trim
// keeps (or leaves) at least MinAudioClipMs of it.
const (
	MaxAudioDurationMs = 2 * 60 * 60 * 1000
	MinAudioClipMs     = 100
)

// AudioStepOp is one audio edit.
type AudioStepOp string

const (
	// AudioTrim keeps a part of the audio, or cuts it out.
	AudioTrim AudioStepOp = "trim"
	// AudioVolume makes the audio louder or quieter.
	AudioVolume AudioStepOp = "volume"
	// AudioFade fades the audio in from silence, out to it, or both.
	AudioFade AudioStepOp = "fade"
	// AudioSpeed plays the audio faster or slower.
	AudioSpeed AudioStepOp = "speed"
	// AudioPitch moves the audio up or down in key, at the same speed.
	AudioPitch AudioStepOp = "pitch"
	// AudioDenoise turns steady background noise down.
	AudioDenoise AudioStepOp = "denoise"
	// AudioSilence cuts the pauses out.
	AudioSilence AudioStepOp = "silence"
	// AudioJoin adds other audio files after this one.
	AudioJoin AudioStepOp = "join"
)

// Speed modes.
const (
	// SpeedTempo changes the speed and keeps the pitch: speech at 1.5x.
	SpeedTempo = "tempo"
	// SpeedRate changes both, as a record played at the wrong speed does.
	SpeedRate = "rate"
)

// Denoise strengths.
const (
	DenoiseLight  = "light"
	DenoiseMedium = "medium"
	DenoiseStrong = "strong"
)

// Speed, pitch, silence and join limits.
const (
	// MinAudioSpeed and MaxAudioSpeed bound a speed factor.
	MinAudioSpeed = 0.5
	MaxAudioSpeed = 2.0
	// MaxAudioSemitones is the most a pitch step moves the key, either way.
	MaxAudioSemitones = 12
	// MinSilenceDb and MaxSilenceDb bound the level under which a silence
	// step hears silence; DefaultSilenceDb suits a recording made in a room.
	MinSilenceDb     = -70
	MaxSilenceDb     = -20
	DefaultSilenceDb = -45
	// MinSilenceMs and MaxSilenceMs bound how long a pause must be to be
	// cut; MaxSilenceKeepMs is the most of each pause that is kept.
	MinSilenceMs     = 200
	MaxSilenceMs     = 10_000
	MaxSilenceKeepMs = 2_000
	// MaxAudioJoinFiles is how many files one join step adds.
	MaxAudioJoinFiles = 10
	// MaxAudioCrossfadeMs is the longest a join's crossfade can be.
	MaxAudioCrossfadeMs = 10_000
)

// Volume modes.
const (
	// VolumeGain changes the level by GainDb.
	VolumeGain = "gain"
	// VolumeNormalize brings the loudness to TargetLufs. The worker measures
	// the audio and fills in GainDb, the gain that takes it there.
	VolumeNormalize = "normalize"
)

// Volume and fade limits.
const (
	// MaxAudioGainDb is the most a gain step changes the level, either way.
	MaxAudioGainDb = 20
	// MaxNormalizeGainDb is the most normalizing raises the level: past it a
	// recording is mostly noise, and the noise is what would get loud.
	MaxNormalizeGainDb = 30
	// MinAudioLufs and MaxAudioLufs bound a normalize target.
	MinAudioLufs = -30
	MaxAudioLufs = -5
	// DefaultAudioLufs is the target streaming services play music at.
	DefaultAudioLufs = -14
	// MaxAudioFadeMs is the longest a fade in or out can be.
	MaxAudioFadeMs = 60_000
)

// Trim modes.
const (
	TrimKeep   = "keep"
	TrimRemove = "remove"
)

// AudioStep is one edit, in the timeline of the version it is applied to.
// Which fields apply depends on Op:
//
//	trim    StartMs, EndMs: the part, end exclusive; Mode TrimKeep keeps
//	        only it, TrimRemove cuts it out and joins what is left
//	volume  Mode VolumeGain: GainDb. Mode VolumeNormalize: TargetLufs, and
//	        once Measured, the GainDb that reaches it
//	fade    FadeInMs from the start; FadeOutMs to the end, which starts at
//	        StartMs (the length less FadeOutMs)
//	speed   Factor, between MinAudioSpeed and MaxAudioSpeed; Mode SpeedTempo
//	        keeps the pitch, SpeedRate moves it with the speed
//	pitch   Semitones, up or down, at the same speed
//	denoise Mode: DenoiseLight, DenoiseMedium or DenoiseStrong
//	silence ThresholdDb: what is quieter is silence. MinSilenceMs: a pause
//	        that long or longer is cut, down to KeepMs of it
//	join    Files: the uploads added after the audio, in order, each one
//	        CrossfadeMs into the one before it (0 joins them end to end).
//	        A job reads them from its message's Inputs: every join step's
//	        files of the chain, in chain order
type AudioStep struct {
	Op      AudioStepOp `json:"op" bson:"op"`
	StartMs int64       `json:"start_ms" bson:"start_ms"`
	EndMs   int64       `json:"end_ms" bson:"end_ms"`
	Mode    string      `json:"mode,omitempty" bson:"mode,omitempty"`

	GainDb     float64 `json:"gain_db,omitempty" bson:"gain_db,omitempty"`
	TargetLufs float64 `json:"target_lufs,omitempty" bson:"target_lufs,omitempty"`
	// Measured is set by the worker on a normalize step once GainDb is the
	// measured gain, so a later version of the chain does not measure again.
	Measured bool `json:"measured,omitempty" bson:"measured,omitempty"`

	FadeInMs  int64 `json:"fade_in_ms,omitempty" bson:"fade_in_ms,omitempty"`
	FadeOutMs int64 `json:"fade_out_ms,omitempty" bson:"fade_out_ms,omitempty"`

	Factor    float64 `json:"factor,omitempty" bson:"factor,omitempty"`
	Semitones int     `json:"semitones,omitempty" bson:"semitones,omitempty"`

	ThresholdDb  float64 `json:"threshold_db,omitempty" bson:"threshold_db,omitempty"`
	MinSilenceMs int64   `json:"min_silence_ms,omitempty" bson:"min_silence_ms,omitempty"`
	KeepMs       int64   `json:"keep_ms,omitempty" bson:"keep_ms,omitempty"`

	Files       []string `json:"files,omitempty" bson:"files,omitempty"`
	CrossfadeMs int64    `json:"crossfade_ms,omitempty" bson:"crossfade_ms,omitempty"`
}

// FailSilent means an edit left no sound at all: a silence step that found
// nothing but silence.
const FailSilent = "all_silent"

// FailTooLong means an audio file is longer than MaxAudioDurationMs.
const FailTooLong = "too_long"

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// Input is one stored file a job reads besides InputKey. A document may be
// opened from images as well as PDFs: each image becomes a page.
type Input struct {
	// ID is the upload's, which the pages made from it carry (PageInfo.File).
	ID   string `json:"id,omitempty"`
	Key  string `json:"key"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	// Password opens the input if it is an encrypted PDF. Like a step's
	// password it is only ever in the job message.
	Password string `json:"password,omitempty"`
}

// JobMessage is published by the API and consumed by a worker.
type JobMessage struct {
	JobID      string    `json:"job_id"`
	FileID     string    `json:"file_id"`
	SessionID  string    `json:"session_id"`
	Seq        int       `json:"seq"`
	Kind       Kind      `json:"kind"`
	Operation  Operation `json:"operation"`
	SourceKey  string    `json:"source_key"`
	SourceName string    `json:"source_name"`
	SourceMime string    `json:"source_mime"`
	// InputKey is what the job starts from: the original for OpSource, the
	// parent version's intermediate for OpEdit.
	InputKey string `json:"input_key"`
	// Animation is the input's frame layout, when it has more than one.
	Animation *Animation `json:"animation,omitempty"`
	// Step is the one edit an OpEdit job applies; nil when only the encoding
	// changes, in which case the parent's intermediate is reused as is.
	Step *ImageStep `json:"step,omitempty"`
	// Encode is how an OpEdit job writes its result. OpSource ignores it.
	Encode *Encode `json:"encode,omitempty"`
	// DocStep is the one edit an OpEdit document job applies.
	DocStep *DocumentStep `json:"doc_step,omitempty"`
	// Inputs are the files a document job reads: every file the document is
	// opened from for OpSource (InputKey is the first of them), the files an
	// insert step adds for OpEdit.
	Inputs []Input `json:"inputs,omitempty"`
	// Repair makes an OpSource job rewrite every PDF it opens through qpdf,
	// rebuilding its cross-reference table and recovering what it can, even
	// one that reads well enough as it is. A PDF that cannot be read at all
	// is repaired either way.
	Repair bool `json:"repair,omitempty"`
	// Pages are the parent version's pages, for an OpEdit document job.
	Pages []PageInfo `json:"pages,omitempty"`
	// AudioSteps are every step from the original to the version an OpEdit
	// audio job makes, oldest first, this version's own last. An audio job
	// always starts from the original (InputKey), so a version is decoded
	// and encoded once however long its chain is.
	AudioSteps []AudioStep `json:"audio_steps,omitempty"`
	// AudioEncode is how an OpEdit audio job writes its result.
	AudioEncode *AudioEncode `json:"audio_encode,omitempty"`
	// OutputPrefix is where the job stores what it makes, ending in "/".
	OutputPrefix string    `json:"output_prefix"`
	CreatedAt    time.Time `json:"created_at"`
}

// JobResult is published by a worker once processing finishes and consumed by
// the API, which owns the database.
type JobResult struct {
	JobID           string `json:"job_id"`
	Status          Status `json:"status"`
	ResultKey       string `json:"result_key,omitempty"`
	ResultName      string `json:"result_name,omitempty"`
	ResultSize      int64  `json:"result_size,omitempty"`
	ResultMime      string `json:"result_mime,omitempty"`
	IntermediateKey string `json:"intermediate_key,omitempty"`
	PreviewKey      string `json:"preview_key,omitempty"`
	// Width and Height are one frame's size.
	Width     int        `json:"width,omitempty"`
	Height    int        `json:"height,omitempty"`
	Animation *Animation `json:"animation,omitempty"`
	// Encode is how the result was actually written: for OpSource, the
	// settings read off the original; for OpEdit, the requested ones with the
	// quality a size target landed on.
	Encode *Encode `json:"encode,omitempty"`
	// Pages are a document version's pages.
	Pages []PageInfo `json:"pages,omitempty"`
	// Audio is what an audio version measured, and AudioEncode how it was
	// written: for OpSource, what was read off the original.
	Audio       *AudioInfo   `json:"audio,omitempty"`
	AudioEncode *AudioEncode `json:"audio_encode,omitempty"`
	// AudioStep is the last step of the chain as the worker applied it: a
	// normalize step with its measured gain.
	AudioStep *AudioStep `json:"audio_step,omitempty"`
	Error     string     `json:"error,omitempty"`
	// Code says why a job failed, when it is something the user can act on;
	// empty for anything else.
	Code       string    `json:"code,omitempty"`
	FinishedAt time.Time `json:"finished_at"`
}
