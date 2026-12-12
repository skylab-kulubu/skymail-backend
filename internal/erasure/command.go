package erasure

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/strictjson"
)

// ParseRequest reads only the two identifiers in core's erasure event.
// ParseReplay accepts the corresponding backup-stream field names and an
// optional empty emails array (the emitter's address-free fallback).
func ParseRequest(data []byte) (Command, bool) { return parseIDs(data, "sub") }

func ParseReplay(data []byte) (Command, bool) { return parseIDs(data, "subject_id") }

func parseIDs(data []byte, subjectKey string) (Command, bool) {
	var optional []string
	if subjectKey == "subject_id" {
		optional = []string{"emails"}
	}
	fields, ok := strictjson.Object(data, []string{"request_id", subjectKey}, optional...)
	if !ok {
		return Command{}, false
	}
	if raw := fields["emails"]; raw != nil {
		var emails []json.RawMessage
		if json.Unmarshal(raw, &emails) != nil || emails == nil || len(emails) != 0 {
			return Command{}, false
		}
	}
	var request, subject string
	if json.Unmarshal(fields["request_id"], &request) != nil || json.Unmarshal(fields[subjectKey], &subject) != nil {
		return Command{}, false
	}
	id, err := uuid.Parse(request)
	if err != nil || id == uuid.Nil || id.String() != request || request == subject {
		return Command{}, false
	}
	sub, err := uuid.Parse(subject)
	if err != nil || sub == uuid.Nil || sub.String() != subject || subject == addresses.ErasedOwner {
		return Command{}, false
	}
	return Command{RequestID: id, Subject: subject}, true
}

// completeCounts accepts only the fixed fields safe to return to core or
// the replay operator. Old receipts omitted one key when no draft had been
// deleted from the mailbox. Read that as zero, leaving the evidence intact.
func completeCounts(counts map[string]int64) error {
	if len(counts) == len(CountKeys)-1 {
		if _, ok := counts["drafts_deleted_from_mailbox"]; !ok {
			counts["drafts_deleted_from_mailbox"] = 0
		}
	}
	if len(counts) != len(CountKeys) {
		return errCounts
	}
	for _, key := range CountKeys {
		if n, ok := counts[key]; !ok || n < 0 {
			return errCounts
		}
	}
	return nil
}

var errCounts = errors.New("erasure: invalid receipt counts")

// ValidFor guards the wire formats even if the stored result was malformed.
func (r Receipt) ValidFor(id uuid.UUID) bool {
	return r.RequestID == id && !r.CompletedAt.IsZero() && len(r.Counts) == len(CountKeys) && completeCounts(r.Counts) == nil
}

// JSON null is not a zero count. Reject it before merging draft progress.
func readCounts(raw []byte) (map[string]int64, error) {
	var stored map[string]*int64
	if json.Unmarshal(raw, &stored) != nil || stored == nil {
		return nil, errCounts
	}
	counts := make(map[string]int64, len(stored))
	for k, n := range stored {
		if n == nil || *n < 0 || !slices.Contains(CountKeys, k) {
			return nil, errCounts
		}
		counts[k] = *n
	}
	return counts, nil
}
