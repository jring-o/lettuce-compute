package lettucev1

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestSharedArtifactsDigest(t *testing.T) {
	if got := SharedArtifactsDigest(nil); got != nil {
		t.Fatalf("ordinary work should omit the digest, got %x", got)
	}
	files := []*SharedArtifact{
		{Name: "mesh", Url: "https://example.org/mesh", Sha256: strings.Repeat("a", 64), SizeBytes: 4096},
		{Name: "index", Url: "https://example.org/index", Sha256: strings.Repeat("b", 64)},
	}
	// Wire format vector, including a file with unspecified size.
	const want = "48024c2f01d75340fb19c50f0b10c42010a353158b21458086aa58530cc4ee75"
	if got := hex.EncodeToString(SharedArtifactsDigest(files)); got != want {
		t.Fatalf("shared file digest = %s, want %s", got, want)
	}
}
