package limits

import (
	"errors"
	"math"
	"testing"
)

func TestPixels(t *testing.T) {
	for _, ok := range [][2]int{{1, 1}, {16320, 12240}, {20000, 10000}} {
		if err := Pixels(ok[0], ok[1]); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range [][2]int{{16000, 16000}, {20000, 10001}, {math.MaxInt, math.MaxInt}} {
		if err := Pixels(bad[0], bad[1]); !errors.Is(err, ErrTooManyPixels) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}
