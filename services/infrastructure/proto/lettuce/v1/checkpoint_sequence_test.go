package lettucev1

import (
	"fmt"
	"math"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLatestCheckpointSequence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		latest int32
		ok     bool
	}{
		{"Stored", StaleCheckpointSequenceError(7), 7, true},
		{"NoneStored", StaleCheckpointSequenceError(0), 0, true},
		{"Wrapped", fmt.Errorf("save: %w", StaleCheckpointSequenceError(3)), 3, true},
		{"LargestFollowable", StaleCheckpointSequenceError(math.MaxInt32 - 1), math.MaxInt32 - 1, true},
		// No sequence can follow the largest int32.
		{"Largest", StaleCheckpointSequenceError(math.MaxInt32), 0, false},
		{"WithoutDetail", status.Error(codes.AlreadyExists, "checkpoint sequence must be greater than 7"), 0, false},
		{"OtherCode", status.Error(codes.Unavailable, "connection reset"), 0, false},
		{"NotAnError", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			latest, ok := LatestCheckpointSequence(tc.err)
			if latest != tc.latest || ok != tc.ok {
				t.Errorf("LatestCheckpointSequence(%v) = %d, %t; want %d, %t", tc.err, latest, ok, tc.latest, tc.ok)
			}
		})
	}
}
