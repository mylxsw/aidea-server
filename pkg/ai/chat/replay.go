package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mylxsw/aidea-server/pkg/ai/anthropic"
	"github.com/redis/go-redis/v9"
)

// A client may echo only the opaque call ID. Never put native signatures or
// thinking text into that ID. Expired references fail closed, without a retry.
const (
	replayMarker        = ".aidea."
	replayTTL           = 30 * time.Minute
	maxReplaySize       = 128 << 10
	maxReplayPerRequest = 1 << 20
)

type nativeReplay struct {
	Blocks    []anthropic.MessageContent `json:"blocks,omitempty"`
	Signature string                     `json:"signature,omitempty"`
}

type replayScope struct {
	owner int64
	db    *redis.Client
}

func (req *Request) BindReplay(userID int64, db *redis.Client) {
	req.replay = replayScope{userID, db}
	req.restored = nil
}

// Standalone adapters without the server's Redis connection share a bounded
// process-local ring. No timers or cleanup goroutines are needed.
var localReplay struct {
	sync.Mutex
	next    int
	entries [256]struct {
		key     string
		data    []byte
		expires time.Time
	}
}

func (s replayScope) key(id string) string {
	return fmt.Sprintf("chat:replay:%d:%s", s.owner, id)
}

func replayID(id string) string {
	return id + replayMarker + uuid.NewString()
}

func (s replayScope) save(ctx context.Context, id string, state nativeReplay) (string, error) {
	if len(state.Blocks) == 0 && state.Signature == "" {
		return id, nil
	}
	ref := replayID(id)
	return ref, s.put(ctx, ref, state)
}

func (state nativeReplay) validate() error {
	if len(state.Blocks) == 0 {
		if state.Signature == "" {
			return invalidRequest("empty tool replay data")
		}
		return nil
	}
	for _, b := range state.Blocks {
		switch b.Type {
		case "thinking":
			if b.Thinking == nil || b.Signature == "" {
				return invalidRequest("incomplete native thinking block")
			}
		case "redacted_thinking":
			if b.Data == "" {
				return invalidRequest("missing redacted thinking data")
			}
		case "tool_use":
			if b.ID == "" {
				return invalidRequest("missing native tool ID")
			}
		case "text":
			if b.Text == "" {
				return invalidRequest("missing native text")
			}
		default:
			return invalidRequest("unknown native replay block")
		}
	}
	return nil
}

func (s replayScope) put(ctx context.Context, ref string, state nativeReplay) error {
	if err := state.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil || len(data) > maxReplaySize {
		return errors.New("native tool metadata exceeds replay limit")
	}
	key := s.key(ref)
	if s.db != nil {
		return s.db.Set(ctx, key, data, replayTTL).Err()
	}
	localReplay.Lock()
	defer localReplay.Unlock()
	entry := &localReplay.entries[localReplay.next]
	entry.key, entry.data, entry.expires = key, data, time.Now().Add(replayTTL)
	localReplay.next = (localReplay.next + 1) % len(localReplay.entries)
	return nil
}

func (s replayScope) load(ctx context.Context, ref string) ([]byte, error) {
	key := s.key(ref)
	if s.db != nil {
		data, err := s.db.Get(ctx, key).Bytes()
		if !errors.Is(err, redis.Nil) {
			return data, err
		}
	} else {
		localReplay.Lock()
		defer localReplay.Unlock()
		for _, entry := range localReplay.entries {
			if entry.key == key && time.Now().Before(entry.expires) {
				return entry.data, nil
			}
		}
	}
	return nil, invalidRequest("missing or expired tool replay data; restart this tool turn")
}

func nativeID(id string) string {
	id, _, _ = strings.Cut(id, replayMarker)
	id, _, _ = strings.Cut(id, ".sig.")
	return id
}

// Restore before counting context. Keep the wire ID for matching results, and
// use only native IDs for estimates, diagnostics and provider requests.
func (req *Request) RestoreTools(ctx context.Context) error {
	if !req.Messages.hasTools() {
		return nil
	}
	var total int
	states := map[string]nativeReplay{}
	var copied bool
	for i, m := range req.Messages {
		for j, call := range m.ToolCalls {
			if !strings.Contains(call.ID, replayMarker) {
				continue
			}
			state, ok := req.restored[call.ID]
			if !ok {
				data, err := req.replay.load(ctx, call.ID)
				if err != nil {
					return err
				}
				total += len(data)
				if total > maxReplayPerRequest {
					return invalidRequest("tool replay metadata too large")
				}
				if len(data) > maxReplaySize || json.Unmarshal(data, &state) != nil {
					return invalidRequest("invalid tool replay data")
				}
			}
			if err := state.validate(); err != nil {
				return err
			}
			states[call.ID] = state
			if len(state.Blocks) == 0 {
				continue
			}
			// Claude uses one reference on the first call for the entire ordered reply.
			if j != 0 {
				return invalidRequest("invalid Claude tool order")
			}
			var thinking, text strings.Builder
			n := 0
			for _, b := range state.Blocks {
				switch b.Type {
				case "thinking":
					thinking.WriteString(*b.Thinking)
				case "text":
					text.WriteString(b.Text)
				case "tool_use":
					if n >= len(m.ToolCalls) || nativeID(m.ToolCalls[n].ID) != b.ID {
						return invalidRequest("mismatched Claude tool calls")
					}
					n++
				}
			}
			if n != len(m.ToolCalls) {
				return invalidRequest("missing Claude tool calls")
			}
			if !copied {
				req.Messages = slices.Clone(req.Messages)
				copied = true
			}
			req.Messages[i].ReasoningContent = thinking.String()
			req.Messages[i].Content = text.String()
			req.Messages[i].MultipartContents = nil
		}
	}
	req.restored = states
	return nil
}
