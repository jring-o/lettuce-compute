package lettucev1

import (
	"math"
	"strconv"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The head answers a SaveCheckpoint whose sequence does not advance the
// volunteer's own checkpoint chain with ALREADY_EXISTS. The status carries an
// ErrorInfo with this reason and domain, and the latest sequence the head
// stores for that volunteer's copy of the work unit under the metadata key
// below, so a client that fell behind can continue above it.
const (
	CheckpointSequenceStaleReason = "CHECKPOINT_SEQUENCE_STALE"
	checkpointErrorDomain         = "lettuce.volunteer.v1"
	latestSequenceKey             = "latest_sequence"
)

// StaleCheckpointSequenceError returns the head's answer to a SaveCheckpoint
// whose sequence is not above latest, the highest sequence it stores for the
// volunteer's copy of the work unit.
func StaleCheckpointSequenceError(latest int32) error {
	st := status.Newf(codes.AlreadyExists, "checkpoint sequence must be greater than %d", latest)
	if detailed, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   CheckpointSequenceStaleReason,
		Domain:   checkpointErrorDomain,
		Metadata: map[string]string{latestSequenceKey: strconv.FormatInt(int64(latest), 10)},
	}); err == nil {
		st = detailed
	}
	return st.Err()
}

// LatestCheckpointSequence returns the sequence the head reported in an
// answer built by StaleCheckpointSequenceError. It reports false for any other
// error, including an ALREADY_EXISTS without that detail, and for the largest
// int32, above which no sequence could follow.
func LatestCheckpointSequence(err error) (int32, bool) {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.AlreadyExists {
		return 0, false
	}
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || info.GetReason() != CheckpointSequenceStaleReason || info.GetDomain() != checkpointErrorDomain {
			continue
		}
		latest, err := strconv.ParseInt(info.GetMetadata()[latestSequenceKey], 10, 32)
		if err == nil && latest >= 0 && latest < math.MaxInt32 {
			return int32(latest), true
		}
	}
	return 0, false
}
