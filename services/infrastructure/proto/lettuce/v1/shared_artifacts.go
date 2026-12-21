package lettucev1

import (
	"crypto/sha256"
	"encoding/binary"
)

// SharedArtifactsDigest identifies the ordered file declarations for
// StartWork without sending potentially large URLs back to the head.
// Clients still verify the contents of each file separately.
func SharedArtifactsDigest(files []*SharedArtifact) []byte {
	if len(files) == 0 {
		return nil
	}
	h := sha256.New()
	var buf [8]byte
	writeNumber := func(n uint64) {
		binary.BigEndian.PutUint64(buf[:], n)
		h.Write(buf[:])
	}
	writeString := func(s string) {
		writeNumber(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeNumber(uint64(len(files)))
	for _, file := range files {
		writeString(file.GetName())
		writeString(file.GetUrl())
		writeString(file.GetSha256())
		writeNumber(uint64(file.GetSizeBytes()))
	}
	return h.Sum(nil)
}
