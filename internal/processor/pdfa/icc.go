package pdfa

import (
	"encoding/binary"
	"math"
)

// srgbProfile is an ICC v2 display profile for sRGB IEC 61966-2.1, built
// here instead of shipped: a matrix/TRC profile is a few fixed numbers (the
// sRGB primaries adapted to D50 with Bradford, and the sRGB tone curve), and
// generating it leaves no third-party file whose licence would need
// tracking. It is what the output intent of a PDF/A made from an RGB or grey
// document points to.
var srgbProfile = buildSRGB()

// srgbName is how the output intent names the profile's condition.
const srgbName = "sRGB IEC61966-2.1"

func buildSRGB() []byte {
	type tag struct {
		sig  string
		data []byte
	}
	curve := srgbCurve(1024)
	tags := []tag{
		{"desc", textDescription(srgbName)},
		{"cprt", text("No copyright, use freely")},
		{"wtpt", xyz(0.9642, 1.0, 0.8249)},
		{"rXYZ", xyz(0.4360747, 0.2225045, 0.0139322)},
		{"gXYZ", xyz(0.3850649, 0.7168786, 0.0971045)},
		{"bXYZ", xyz(0.1430804, 0.0606169, 0.7141733)},
		{"rTRC", curve},
		{"gTRC", curve},
		{"bTRC", curve},
	}

	const header = 128
	table := 4 + 12*len(tags)
	offset := header + table
	var body []byte
	entries := make([]byte, 0, table)
	entries = binary.BigEndian.AppendUint32(entries, uint32(len(tags)))
	for _, t := range tags {
		for len(body)%4 != 0 {
			body = append(body, 0)
		}
		entries = append(entries, t.sig...)
		entries = binary.BigEndian.AppendUint32(entries, uint32(offset+len(body)))
		entries = binary.BigEndian.AppendUint32(entries, uint32(len(t.data)))
		body = append(body, t.data...)
	}
	for len(body)%4 != 0 {
		body = append(body, 0)
	}

	size := header + table + len(body)
	h := make([]byte, header)
	binary.BigEndian.PutUint32(h[0:], uint32(size))
	binary.BigEndian.PutUint32(h[8:], 0x02100000) // version 2.1
	copy(h[12:], "mntr")
	copy(h[16:], "RGB ")
	copy(h[20:], "XYZ ")
	// 2026-01-01 00:00:00: a fixed date keeps the profile, and so every
	// file made with it, byte-for-byte reproducible.
	binary.BigEndian.PutUint16(h[24:], 2026)
	binary.BigEndian.PutUint16(h[26:], 1)
	binary.BigEndian.PutUint16(h[28:], 1)
	copy(h[36:], "acsp")
	binary.BigEndian.PutUint32(h[64:], 0) // perceptual
	copy(h[68:], xyzNumbers(0.9642, 1.0, 0.8249))

	out := make([]byte, 0, size)
	out = append(out, h...)
	out = append(out, entries...)
	return append(out, body...)
}

func s15f16(f float64) []byte {
	return binary.BigEndian.AppendUint32(nil, uint32(int32(math.Round(f*65536))))
}

func xyzNumbers(x, y, z float64) []byte {
	return append(append(s15f16(x), s15f16(y)...), s15f16(z)...)
}

func xyz(x, y, z float64) []byte {
	return append([]byte("XYZ \x00\x00\x00\x00"), xyzNumbers(x, y, z)...)
}

func text(s string) []byte {
	return append(append([]byte("text\x00\x00\x00\x00"), s...), 0)
}

// textDescription is the v2 'desc' type: an ASCII string, then empty
// Unicode and ScriptCode parts.
func textDescription(s string) []byte {
	b := []byte("desc\x00\x00\x00\x00")
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)+1))
	b = append(append(b, s...), 0)
	b = binary.BigEndian.AppendUint32(b, 0) // Unicode language
	b = binary.BigEndian.AppendUint32(b, 0) // Unicode count
	b = binary.BigEndian.AppendUint16(b, 0) // ScriptCode code
	b = append(b, 0)                        // ScriptCode count
	return append(b, make([]byte, 67)...)
}

// srgbCurve samples the sRGB transfer function, encoded value to linear
// light, at n points.
func srgbCurve(n int) []byte {
	b := []byte("curv\x00\x00\x00\x00")
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	for i := range n {
		c := float64(i) / float64(n-1)
		var v float64
		if c <= 0.04045 {
			v = c / 12.92
		} else {
			v = math.Pow((c+0.055)/1.055, 2.4)
		}
		b = binary.BigEndian.AppendUint16(b, uint16(math.Round(v*65535)))
	}
	return b
}
