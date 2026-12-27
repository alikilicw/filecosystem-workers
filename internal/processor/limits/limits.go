// Package limits holds the checks every processor makes before it decodes an
// uploaded file.
package limits

import (
	"errors"
	"fmt"

	"github.com/alikilicw/filecosystem-workers/internal/contracts"
)

// ErrTooManyPixels means an image is larger than contracts.MaxImagePixels.
var ErrTooManyPixels = errors.New("image has too many pixels")

// Pixels checks an image's size, as its header gives it. libvips decodes
// lazily, so a check right after loading comes before the expensive part.
func Pixels(width, height int) error {
	if width > 0 && height > contracts.MaxImagePixels/width {
		return fmt.Errorf("%w: %d x %d", ErrTooManyPixels, width, height)
	}
	return nil
}
