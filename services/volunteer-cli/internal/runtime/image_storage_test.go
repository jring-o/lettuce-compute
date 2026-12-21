package runtime

import (
	"context"
	"errors"
	"math"
	"testing"
)

func TestImageEstimateIndependentLayerFamilies(t *testing.T) {
	const g = int64(1 << 30)
	img := ImageSummary{Size: 6 * g, SharedSize: 5 * g}
	pair := DedupedImageBytes([]ImageSummary{img, img})
	got := DedupedImageBytes([]ImageSummary{img, img, img, img})
	if pair < 7*g || pair > 12*g {
		t.Errorf("invalid estimate for two images: %d", pair)
	}
	if got < 14*g || got > 24*g {
		t.Errorf("two disjoint image pairs need at least 14 GiB, estimated %d GiB", got/g)
	}
}

func TestImageEstimateNeedsContentIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		images []ImageSummary
		want   int64
	}{
		{"multiple tags, one ID", []ImageSummary{{ID: "sha256:a", Size: 9}, {ID: "sha256:a", Size: 9}}, 9},
		{"different observations of one ID", []ImageSummary{{ID: "x", Size: 4}, {ID: "x", Size: 9}}, 9},
		{"no IDs", []ImageSummary{{Size: 8}, {Size: 8}}, 16},
		{"shared outside the selection", []ImageSummary{{ID: "a", Size: 8, SharedSize: 7}, {ID: "b", Size: 8, SharedSize: 7}}, 16},
		{"unknown shared sizes", []ImageSummary{{ID: "a", Size: 8, SharedSize: -1}, {ID: "b", Size: 8, SharedSize: 0}}, 16},
		{"overflow", []ImageSummary{{ID: "a", Size: math.MaxInt64}, {ID: "b", Size: 10}}, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DedupedImageBytes(tc.images); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWantedImageBytesIncludingPinnedAssignment(t *testing.T) {
	const assigned = "registry.test/pinned@sha256:1"
	images := []ImageSummary{
		{ID: "a", RepoTags: []string{"current:v1"}, Size: 6},
		{ID: "a", RepoTags: []string{"current:v2"}, Size: 6},
		{ID: "b", RepoDigests: []string{assigned}, Size: 8, SharedSize: 6},
		{ID: "c", RepoTags: []string{"unrelated:v1"}, Size: 12, SharedSize: 6},
	}
	mock := &MockDockerClient{
		ImageListFn: func(context.Context) ([]ImageSummary, error) { return images, nil },
		ImageIDFn:   idResolver(map[string]string{"short:v1": "b", "absent:v1": "d"}),
	}
	cr := reaperTestRuntime(t, mock)
	ctx := t.Context()
	if got, ok := cr.WantedImageBytesIncluding(ctx, assigned); !ok || got != 8 {
		t.Fatalf("without a wanted list: got %d,%t want 8,true", got, ok)
	}
	if _, ok := cr.WantedImageBytes(ctx); ok {
		t.Fatal("extra image changed the wanted set")
	}
	cr.SetWantedImages(func() []string { return []string{"current:v2"} })
	for _, tc := range []struct {
		extra string
		want  int64
		ok    bool
	}{
		{"", 6, true}, {"current:v1", 6, true}, {assigned, 14, true}, {"short:v1", 14, true}, {"absent:v1", 0, false}, {"unknown:v1", 0, false},
	} {
		if got, ok := cr.WantedImageBytesIncluding(ctx, tc.extra); got != tc.want || ok != tc.ok {
			t.Fatalf("extra %q: got %d,%t want %d,%t", tc.extra, got, ok, tc.want, tc.ok)
		}
	}
	if got, ok := cr.WantedImageBytes(ctx); !ok || got != 6 {
		t.Fatalf("ordinary estimate changed: %d, %t", got, ok)
	}
	images[2].Size = -1
	if _, ok := cr.WantedImageBytesIncluding(ctx, assigned); ok {
		t.Fatal("unknown size counted as known")
	}
	mock.ImageListFn = func(context.Context) ([]ImageSummary, error) { return nil, errors.New("engine unavailable") }
	if _, ok := cr.WantedImageBytesIncluding(ctx, assigned); ok {
		t.Fatal("missing list counted as known")
	}
}
