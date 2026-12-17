package rweb

import "io"

// Lengths a peer declares, and the memory they are allowed to cost (R-01).
//
// A request's Content-Length, a chunk-size line, a WebSocket frame header
// and a stream's stated size all name a length before any of its bytes have
// arrived. Reserving that length at once lets a few dozen bytes of header
// cost the whole cap in memory (100 MB per request body, 10 MB per WebSocket
// frame by default), held for as long as the peer then stalls. So a buffer
// grows with the bytes that do arrive instead:
//
//	have = bytes already in the buffer, left = declared bytes still to come
//
//	reserve the next step = min(left, max(declaredReserveMax, have))
//
//	declared 100 MB, nothing sent      64 KB reserved, and no more
//	declared 100 MB, 1 MB arrived      ~2 MB reserved (the buffer doubles)
//	declared 100 KB                    64 KB, then the last 36 KB
//	declared ≤ 64 KB                   all of it, in one allocation, as before
//
// A buffer is therefore never more than about twice what has arrived (plus
// the first 64 KB, and append's rounding). Each growth copies what is held,
// but doubling keeps the copying linear: a body that arrives whole is
// copied about once more than before. Once half a body is in, the step is
// the whole remainder, so its last growth is exact.
//
// Used by: request bodies (bufferBodyUpTo, request_body.go), WebSocket frame
// payloads (readFrame, websocket.go) and a stream read into memory
// (materializeBody, Response.go).

// declaredReserveMax is the most of a declared length reserved before its
// bytes arrive. 64 KB: payloads and bodies up to it (nearly every form post,
// JSON request and WebSocket message) still take exactly one allocation, and
// a stalled peer holds at most this much per buffer.
const declaredReserveMax = 64 << 10

// declaredGrowStep is how much room to add to a buffer holding have bytes
// when left more are declared (left > 0): the rule above.
func declaredGrowStep(have, left int64) int64 {
	return min(left, max(declaredReserveMax, have))
}

// growExact returns b with room for at least n more bytes. A new array is
// made at exactly len(b)+n, not through append's growth (slices.Grow): asked
// for twice the capacity, append steps up by 1.25 at a time until the length
// fits and lands near 2.4 times, overshooting the doubling chosen here and,
// for a body of known length, the body's end by up to 40 %. The new array is
// zeroed before the copy, which append's growth skips for the copied part;
// at memory speed that is nothing beside the network time of the bytes.
func growExact(b []byte, n int) []byte {
	if cap(b)-len(b) >= n {
		return b
	}
	nb := make([]byte, len(b), len(b)+n)
	copy(nb, b)
	return nb
}

// readFullGrow appends exactly n bytes from r to dst and returns the
// extended slice, growing it by declaredGrowStep as the bytes arrive rather
// than reserving n first. Room dst already has is used before any growth.
//
// On an error it returns dst extended by what was read, and the error:
// io.EOF if the reader ended before any of the n bytes, io.ErrUnexpectedEOF
// if it ended part way, as io.ReadFull reports them.
func readFullGrow(r io.Reader, dst []byte, n int64) ([]byte, error) {
	start := len(dst)
	end := int64(start) + n
	for int64(len(dst)) < end {
		if len(dst) == cap(dst) {
			dst = growExact(dst, int(declaredGrowStep(int64(len(dst)), end-int64(len(dst)))))
		}
		// Fill the room there is, but never past the n bytes asked for: the
		// reader may hold more (the next frame, the next request).
		stop := min(int64(cap(dst)), end)
		m, err := io.ReadFull(r, dst[len(dst):stop])
		dst = dst[:len(dst)+m]
		if err != nil {
			if err == io.EOF && len(dst) > start {
				err = io.ErrUnexpectedEOF
			}
			return dst, err
		}
	}
	return dst, nil
}
