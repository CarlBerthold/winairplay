package tray

import "encoding/binary"

// buildAirPlayIconDIB generates a crisp 16x16 32-bit BGRA Windows ICON DIB
// (BITMAPINFOHEADER + XOR BGRA pixels + AND mask) depicting an AirPlay speaker
// badge (rounded dark slate tile with white triangle + acoustic arcs, or
// emerald accent when active). Zero external assets required.
func buildAirPlayIconDIB(active bool) []byte {
	const w, h = 16, 16
	// 40-byte BITMAPINFOHEADER + 16*16*4 BGRA pixels + 16*4 AND mask rows (DWORD-aligned)
	buf := make([]byte, 40+w*h*4+h*4)

	binary.LittleEndian.PutUint32(buf[0:4], 40)      // biSize
	binary.LittleEndian.PutUint32(buf[4:8], w)       // biWidth
	binary.LittleEndian.PutUint32(buf[8:12], h*2)    // biHeight (XOR + AND)
	binary.LittleEndian.PutUint16(buf[12:14], 1)     // biPlanes
	binary.LittleEndian.PutUint16(buf[14:16], 32)    // biBitCount
	binary.LittleEndian.PutUint32(buf[16:20], 0)     // BI_RGB
	binary.LittleEndian.PutUint32(buf[20:24], w*h*4) // biSizeImage

	// Colors (BGRA)
	bg := [4]byte{0x2A, 0x24, 0x1E, 0xFF} // dark slate
	fg := [4]byte{0xF5, 0xF5, 0xF5, 0xFF} // crisp white
	if active {
		bg = [4]byte{0x5A, 0xA8, 0x16, 0xFF} // vibrant emerald green
	}

	// Simple 16x16 bitmap pattern (top-to-bottom):
	// '.' = background, '#' = foreground, ' ' = transparent corner
	art := [16]string{
		"  ............  ",
		" .............. ",
		"................",
		"....########....",
		"...#........#...",
		"..#..######..#..",
		"..#.#......#.#..",
		"..#.#..##..#.#..",
		"..#.#......#.#..",
		"..#..........#..",
		".......##.......",
		"......####......",
		".....######.....",
		"....########....",
		" .............. ",
		"  ............  ",
	}

	pixels := buf[40 : 40+w*h*4]
	for y := 0; y < h; y++ {
		// DIB pixels are stored bottom-up.
		srcRow := art[h-1-y]
		for x := 0; x < w; x++ {
			off := (y*w + x) * 4
			switch srcRow[x] {
			case '#':
				copy(pixels[off:off+4], fg[:])
			case '.':
				copy(pixels[off:off+4], bg[:])
			default:
				// Transparent
			}
		}
	}
	return buf
}
