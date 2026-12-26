package used

import "io"

// Name опознаёт том по заголовку, без чтения карт. Пусто: не опознан.
func Name(r io.ReaderAt) string {
	h := make([]byte, headSize)
	r.ReadAt(h, 0)
	for _, p := range probers {
		if p.match(h) {
			return p.name
		}
	}
	return ""
}
