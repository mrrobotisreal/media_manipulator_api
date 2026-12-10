package services

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// MM220: Aperture opens Photoshop files (PSD, PSB) as one flattened picture.
// ImageMagick's PSD coder hands back the file's stored composite as frame [0]
// (the picture Photoshop saves when "Maximize Compatibility" is on), which is
// exactly what the ingest's `in[0]` decode already reads, so no new library.
// This file holds the two PSD facts the ingest and the handler need: the
// 26-byte file header (bits per channel, colour mode, PSD or PSB), and whether
// the server's ImageMagick lists a PSD reader at all.

// PhotoPSDNoCompositeError is a Photoshop file whose frame [0] is missing or
// fully transparent: it was saved without a flattened preview.
type PhotoPSDNoCompositeError struct{}

func (*PhotoPSDNoCompositeError) Error() string {
	return "the Photoshop file has no flattened composite (saved without Maximize Compatibility)"
}

// PSDHeader is what the 26-byte Photoshop header says (Adobe Photoshop File
// Formats Specification, "File Header Section").
type PSDHeader struct {
	Version   int // 1 = PSD, 2 = PSB (large document)
	Channels  int
	Height    int
	Width     int
	Depth     int    // bits per channel: 1, 8, 16 or 32
	ColorMode string // bitmap|gray|indexed|rgb|cmyk|multichannel|duotone|lab|other
}

// psdColorModes maps the header's colour mode number to the analytics enum.
var psdColorModes = map[uint16]string{
	0: "bitmap", 1: "gray", 2: "indexed", 3: "rgb", 4: "cmyk", 7: "multichannel", 8: "duotone", 9: "lab",
}

// ErrNotPSD is returned by ReadPSDHeader when the bytes are not a Photoshop file.
var ErrNotPSD = errors.New("not a Photoshop file")

// IsPhotoPSDExt reports whether ext (with or without the dot, any case) is a
// Photoshop document extension.
func IsPhotoPSDExt(ext string) bool {
	switch strings.ToLower(strings.TrimPrefix(ext, ".")) {
	case "psd", "psb":
		return true
	}
	return false
}

// ReadPSDHeader parses the fixed header: signature "8BPS", version 1 or 2,
// six reserved bytes, channels, height, width, depth, colour mode (all
// big-endian). It never reads past the header.
func ReadPSDHeader(r io.Reader) (PSDHeader, error) {
	var b [26]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return PSDHeader{}, ErrNotPSD
	}
	if string(b[0:4]) != "8BPS" {
		return PSDHeader{}, ErrNotPSD
	}
	v := binary.BigEndian.Uint16(b[4:6])
	if v != 1 && v != 2 {
		return PSDHeader{}, ErrNotPSD
	}
	mode, ok := psdColorModes[binary.BigEndian.Uint16(b[24:26])]
	if !ok {
		mode = "other"
	}
	return PSDHeader{
		Version:   int(v),
		Channels:  int(binary.BigEndian.Uint16(b[12:14])),
		Height:    int(binary.BigEndian.Uint32(b[14:18])),
		Width:     int(binary.BigEndian.Uint32(b[18:22])),
		Depth:     int(binary.BigEndian.Uint16(b[22:24])),
		ColorMode: mode,
	}, nil
}

// ReadPSDHeaderFile is ReadPSDHeader on a file path.
func ReadPSDHeaderFile(path string) (PSDHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return PSDHeader{}, err
	}
	defer f.Close()
	return ReadPSDHeader(f)
}

// psdVersionInfoID is the image resource that says whether the file carries a
// real composite ("Version Info", 0x0421: 4-byte version, then 1 byte
// hasRealMergedData). Photoshop writes 0 there when "Maximize Compatibility"
// is off; the composite section then holds a blank placeholder, and some
// ImageMagick builds flatten the layers themselves instead, which would not be
// the picture Photoshop saved.
const psdVersionInfoID = 0x0421

// psdMaxResourceBytes bounds the image resource scan (thumbnails and ICC
// profiles live there; a real file stays far below this).
const psdMaxResourceBytes = 256 << 20

// PSDMergedData reads the Version Info resource of a Photoshop file. known is
// false when the file has no such resource (older writers, ImageMagick's own
// PSD encoder): the caller then trusts the composite's pixels.
func PSDMergedData(r io.Reader) (known, merged bool, err error) {
	br := bufio.NewReader(r)
	if _, err := ReadPSDHeader(br); err != nil {
		return false, false, err
	}
	u32 := func() (uint32, error) {
		var b [4]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return 0, err
		}
		return binary.BigEndian.Uint32(b[:]), nil
	}
	skip := func(n int64) error {
		_, err := io.CopyN(io.Discard, br, n)
		return err
	}
	colorLen, err := u32()
	if err != nil {
		return false, false, nil
	}
	if err := skip(int64(colorLen)); err != nil {
		return false, false, nil
	}
	resLen, err := u32()
	if err != nil || resLen > psdMaxResourceBytes {
		return false, false, nil
	}
	left := int64(resLen)
	for left >= 12 {
		var head [6]byte // signature (8BIM and friends) + resource id
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return false, false, nil
		}
		id := binary.BigEndian.Uint16(head[4:6])
		nameLen, err := br.ReadByte()
		if err != nil {
			return false, false, nil
		}
		pad := int64(nameLen) + 1 // the Pascal name, padded to an even size
		if pad%2 == 1 {
			pad++
		}
		if err := skip(pad - 1); err != nil {
			return false, false, nil
		}
		size, err := u32()
		if err != nil {
			return false, false, nil
		}
		data := int64(size)
		if data%2 == 1 {
			data++
		}
		left -= 6 + pad + 4 + data
		if id == psdVersionInfoID && size >= 5 {
			var v [5]byte
			if _, err := io.ReadFull(br, v[:]); err != nil {
				return false, false, nil
			}
			return true, v[4] != 0, nil
		}
		if err := skip(data); err != nil {
			return false, false, nil
		}
	}
	return false, false, nil
}

// PhotoPSDCheck refuses a Photoshop file that has no flattened composite: the
// Version Info resource says so, or frame [0] is fully transparent. maxAlpha
// is the ImageMagick seam (nil = the real tool).
func PhotoPSDCheck(ctx context.Context, path string, maxAlpha func(ctx context.Context, path string) (string, error)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	known, merged, err := PSDMergedData(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("read Photoshop header: %w", err)
	}
	if known && !merged {
		return &PhotoPSDNoCompositeError{}
	}
	if maxAlpha == nil {
		maxAlpha = photoPSDCompositeMaxAlpha
	}
	out, err := maxAlpha(ctx, path)
	if err != nil {
		// No readable frame [0]: the composite is missing.
		return &PhotoPSDNoCompositeError{}
	}
	if compositeIsEmpty(out) {
		return &PhotoPSDNoCompositeError{}
	}
	return nil
}

// PSDBitsProp is the analytics value for the header's depth: 1, 8, 16 or 32,
// or "" for anything else (the client then leaves the prop out).
func (h PSDHeader) PSDBitsProp() string {
	switch h.Depth {
	case 1:
		return "1"
	case 8:
		return "8"
	case 16:
		return "16"
	case 32:
		return "32"
	}
	return ""
}

// --- the server's PSD reader (decision 8) ------------------------------------

// PSDSupport is what `convert -list format` says about Photoshop files.
type PSDSupport struct {
	PSD bool // "PSD" is listed with read support
	PSB bool // "PSB" is listed with read support
	// Line is the PSD row as ImageMagick printed it (for the start-up log), or "".
	Line string
}

// Readable reports whether Aperture may accept Photoshop files at all.
func (s PSDSupport) Readable() bool { return s.PSD }

// ParsePSDFormatList reads `convert -list format` (ImageMagick 6) or
// `magick -list format` (ImageMagick 7) output. Both print one row per format:
//
//	IM6:      PSD* PSD       rw+   Adobe Photoshop bitmap
//	IM7:      PSD* PSD       rw+   Adobe Photoshop bitmap
//	          PSB* PSD       rw+   Adobe Large Document Format
//
// The first field is the format name (a trailing "*" marks native blob
// support), the second the coder module (absent in some IM6 builds), then the
// mode: "r" in its first position means the format can be read.
func ParsePSDFormatList(out string) PSDSupport {
	var s PSDSupport
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name := strings.TrimRight(strings.ToUpper(f[0]), "*")
		if name != "PSD" && name != "PSB" {
			continue
		}
		// The mode is the second field when the build prints no module
		// column, else the third.
		mode := ""
		for i := 1; i < len(f) && i <= 2; i++ {
			if isFormatMode(f[i]) {
				mode = f[i]
				break
			}
		}
		readable := strings.HasPrefix(mode, "r")
		switch name {
		case "PSD":
			s.PSD = readable
			s.Line = strings.TrimSpace(line)
		case "PSB":
			s.PSB = readable
		}
	}
	return s
}

// isFormatMode matches ImageMagick's three-letter mode column ("rw+", "r--",
// "-w-", "---").
func isFormatMode(v string) bool {
	if len(v) != 3 {
		return false
	}
	return (v[0] == 'r' || v[0] == '-') && (v[1] == 'w' || v[1] == '-') && (v[2] == '+' || v[2] == '-')
}

// FormatListRunner runs ImageMagick's `-list format` and returns its stdout.
// Tests pass a fake; production uses RunImageMagickFormatList.
type FormatListRunner func(ctx context.Context) (string, error)

// RunImageMagickFormatList runs `convert -list format` (or `magick convert
// -list format` where ImageMagick 7 is installed), exactly once per call.
func RunImageMagickFormatList(ctx context.Context) (string, error) {
	name, args := resolveImageMagickConvertCommand("convert", []string{"-list", "format"})
	stdout, stderr, err := runCommand(ctx, name, args...)
	if err != nil {
		return "", errors.New(name + " -list format: " + err.Error() + " (" + commandTail(stderr, 300) + ")")
	}
	return stdout, nil
}

// CheckPSDSupport runs the format list once and parses it. A runner error is
// "no PSD reader" (fail closed: refusing a PSD up front is better than a
// failed ingest).
func CheckPSDSupport(ctx context.Context, run FormatListRunner) (PSDSupport, error) {
	if run == nil {
		run = RunImageMagickFormatList
	}
	out, err := run(ctx)
	if err != nil {
		return PSDSupport{}, err
	}
	return ParsePSDFormatList(out), nil
}

// compositeIsEmpty interprets the alpha maximum of frame [0]
// (`-alpha extract -format %[fx:maxima]`): 0 means every pixel is transparent.
func compositeIsEmpty(out string) bool {
	v := strings.TrimSpace(out)
	return v == "0" || v == "0.0" || v == "0.00" || v == "-0"
}

// photoPSDCompositeMaxAlpha asks ImageMagick for the largest alpha value of
// frame [0]. An image without an alpha channel reports 1 (opaque).
func photoPSDCompositeMaxAlpha(ctx context.Context, path string) (string, error) {
	args := append([]string{}, imageMagickLimits...)
	args = append(args, path+"[0]", "-alpha", "extract", "-format", "%[fx:maxima]", "info:")
	name := magickBinary()
	stdout, stderr, err := runCommand(ctx, name, args...)
	if err != nil {
		return "", errors.New(name + ": " + err.Error() + " (" + commandTail(stderr, 300) + ")")
	}
	return stdout, nil
}
