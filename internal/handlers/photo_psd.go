package handlers

import (
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/services"
)

// MM220: Aperture opens Photoshop files (PSD, PSB) as one flattened picture,
// the composite Photoshop stored in the file. The server's ImageMagick reads
// it; CheckPSDReader asks it once at start-up whether it can (decision 8).
// Without a reader, PSD and PSB are refused up front with the ordinary
// unsupported-source answer (no failed ingest, no charge) and
// /photo/capabilities reports psd=false, which hides the open screen's line.

// psdState is the start-up answer, read by every request.
type psdState struct {
	mu       sync.RWMutex
	readable bool
	check    func(ctx context.Context, path string) error // nil = services.PhotoPSDCheck
}

// CheckPSDReader runs ImageMagick's `-list format` once through run (nil =
// the real `convert -list format`) and logs whether PSD is listed with read
// support. Call it at start-up; until it has run, Photoshop files are refused.
func (h *PhotoHandler) CheckPSDReader(ctx context.Context, run services.FormatListRunner) services.PSDSupport {
	if h == nil {
		return services.PSDSupport{}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	support, err := services.CheckPSDSupport(ctx, run)
	switch {
	case err != nil:
		h.logger.Warn("photo: PSD reader check failed; Photoshop files (PSD, PSB) are refused", "error", err.Error())
	case support.Readable():
		h.logger.Info("photo: ImageMagick lists a PSD reader; Aperture opens Photoshop files (PSD, PSB) flattened",
			"psd", support.PSD, "psb", support.PSB, "line", support.Line)
	default:
		h.logger.Warn("photo: ImageMagick lists no PSD reader; Photoshop files (PSD, PSB) are refused",
			"psd", support.PSD, "psb", support.PSB, "line", support.Line)
	}
	h.psd.mu.Lock()
	h.psd.readable = err == nil && support.Readable()
	h.psd.mu.Unlock()
	return support
}

// psdReadable reports the start-up answer.
func (h *PhotoHandler) psdReadable() bool {
	if h == nil {
		return false
	}
	h.psd.mu.RLock()
	defer h.psd.mu.RUnlock()
	return h.psd.readable
}

// SetPSDCheck replaces the no-composite check of the stateless routes (tests).
func (h *PhotoHandler) SetPSDCheck(f func(ctx context.Context, path string) error) {
	if h != nil {
		h.psd.mu.Lock()
		h.psd.check = f
		h.psd.mu.Unlock()
	}
}

func (h *PhotoHandler) psdCheck(ctx context.Context, path string) error {
	h.psd.mu.RLock()
	f := h.psd.check
	h.psd.mu.RUnlock()
	if f != nil {
		return f(ctx, path)
	}
	return services.PhotoPSDCheck(ctx, path, nil)
}

// psdBody is the `psd` object of a response: what the header says, for the
// client's photo_psd_opened (bits only when 1, 8, 16 or 32).
func psdBody(hdr services.PSDHeader) gin.H {
	out := gin.H{"colorMode": hdr.ColorMode, "large": hdr.Version == 2}
	switch hdr.Depth {
	case 1, 8, 16, 32:
		out["bits"] = hdr.Depth
	}
	return out
}

// admitPSD gates a Photoshop upload before anything is stored: the server
// must have a PSD reader, the bytes must carry a Photoshop header, and the
// canvas must fit the megapixel ceiling. It writes the refusal itself.
func (h *PhotoHandler) admitPSD(c *gin.Context, fh *multipart.FileHeader) (services.PSDHeader, bool) {
	if !h.psdReadable() {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "photo_unsupported_source", "message": photoUnsupportedMessage})
		return services.PSDHeader{}, false
	}
	f, err := fh.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid multipart request"})
		return services.PSDHeader{}, false
	}
	hdr, err := services.ReadPSDHeader(f)
	_ = f.Close()
	if err != nil || hdr.Width <= 0 || hdr.Height <= 0 {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "photo_unsupported_source", "message": photoUnsupportedMessage})
		return services.PSDHeader{}, false
	}
	if maxMP := h.maxMegapixels(); int64(hdr.Width)*int64(hdr.Height) > int64(maxMP)*1_000_000 {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "photo_too_many_pixels", "maxMegapixels": maxMP, "psd": psdBody(hdr)})
		return services.PSDHeader{}, false
	}
	return hdr, true
}

// psdNoComposite writes the 422 for a file saved without a flattened preview.
func psdNoComposite(c *gin.Context, hdr services.PSDHeader) {
	c.JSON(http.StatusUnprocessableEntity, gin.H{
		"error":   "photo_psd_no_composite",
		"message": "This Photoshop file was saved without a flattened preview",
		"psd":     psdBody(hdr),
	})
}

func isPSDNoComposite(err error) bool {
	var nc *services.PhotoPSDNoCompositeError
	return errors.As(err, &nc)
}
