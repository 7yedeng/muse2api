package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newCreativeFaultFixture(t *testing.T, kind string, count int) (*creativeStore, *creativeConversation, *creativeTurn) {
	t.Helper()
	s, err := openCreativeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	c, err := s.create("owner", "account", "client", "chat", "", "create", "fp-create")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "/v1/images/generations"
	if kind == "video" {
		endpoint = "/v1/videos"
	}
	op, err := s.reserve("owner", c.ID, "account", "operation", "fp-operation", endpoint, kind, 0, nil, count)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, op
}

func TestCreativeStoreFaultPoisonsWritesAndReloadsActualDisk(t *testing.T) {
	for _, phase := range []string{"dispatch", "ack", "terminal"} {
		for _, stage := range []string{"before_write", "after_rename"} {
			t.Run(phase+"/"+stage, func(t *testing.T) {
				s, c, op := newCreativeFaultFixture(t, "image", 1)
				if phase != "dispatch" {
					if err := s.running("owner", op.ID, false); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "terminal" {
					if err := s.accepted("owner", op.ID, "ack-original"); err != nil {
						t.Fatal(err)
					}
				}
				fault := errors.New("synthetic storage failure")
				faults := 0
				s.persistFault = func(point string) error {
					if point == stage {
						faults++
						return fault
					}
					return nil
				}
				var err error
				switch phase {
				case "dispatch":
					err = s.running("owner", op.ID, false)
				case "ack":
					err = s.accepted("owner", op.ID, "ack-original")
				case "terminal":
					err = s.finish("owner", op.ID, "completed", "", []string{"file-" + strings.Repeat("a", 48)})
				}
				if !errors.Is(err, fault) || !s.needsReload() || faults != 1 {
					t.Fatalf("write failure did not poison store: %v reload=%v faults=%d", err, s.needsReload(), faults)
				}
				// The poisoned cache must not overwrite an ACK or a completed
				// snapshot whose rename may already have succeeded.
				if err := s.finish("owner", op.ID, "unknown", "must_not_write", nil); err == nil {
					t.Fatal("poisoned store accepted a terminal update")
				}
				if _, err := s.reserve("owner", c.ID, "account", "new-operation", "fp-new", "/v1/images/generations", "image", 1, nil, 1); err == nil {
					t.Fatal("poisoned store accepted a new operation")
				}
				if _, err := s.create("owner", "account", "client", "other", "", "new-create", "fp-new-create"); err == nil || faults != 1 {
					t.Fatal("poisoned store attempted another disk write")
				}
				root := s.root
				s.close()
				reloaded, err := openCreativeStore(root)
				if err != nil {
					t.Fatal(err)
				}
				defer reloaded.close()
				if reloaded.needsReload() {
					t.Fatal("new writer retained the old poison flag")
				}
				restored := reloaded.turn("owner", op.ID)
				conv := reloaded.conversation("owner", c.ID)
				wantState, wantACK := "unknown", ""
				if phase == "dispatch" && stage == "before_write" {
					wantState = "failed"
				}
				if phase == "terminal" || phase == "ack" && stage == "after_rename" {
					wantACK = "ack-original"
				}
				if phase == "terminal" && stage == "after_rename" {
					wantState = "completed"
				}
				if restored.State != wantState || restored.MessageID != wantACK || conv.LastMessage != wantACK || restored.RequestedN != 1 {
					t.Fatalf("reload trusted stale memory: turn=%+v conversation=%+v", restored, conv)
				}
				if id, err := reloaded.existing("owner", "operation", "fp-operation"); err != nil || id != op.ID {
					t.Fatal("reload lost the original idempotency fence")
				}
				if wantState == "failed" {
					if restored.ErrorCode != "not_dispatched" || conv.Pending != "" || conv.Confirmed != 1 {
						t.Fatal("reserved pre-dispatch slot was not resolved safely")
					}
					if _, err := reloaded.reserve("owner", c.ID, "account", "next", "fp-next", "/v1/images/generations", "image", 1, nil, 1); err != nil {
						t.Fatal("known not-dispatched slot prevented a distinct next operation")
					}
				} else if wantState == "unknown" {
					if conv.Pending != op.ID || conv.Confirmed != 0 {
						t.Fatal("reload released an uncertain operation")
					}
					if _, err := reloaded.reserve("owner", c.ID, "account", "next", "fp-next", "/v1/images/generations", "image", 1, nil, 1); err == nil {
						t.Fatal("unknown outcome allowed a new turn")
					}
					if wantACK != "" {
						// Simulate only recording a successful exact-ACK recovery;
						// this test never calls a generator or any network service.
						if err := reloaded.running("owner", op.ID, true); err != nil {
							t.Fatal(err)
						}
						if err := reloaded.finish("owner", op.ID, "completed", "", []string{"file-" + strings.Repeat("b", 48)}); err != nil {
							t.Fatal(err)
						}
					}
				} else if conv.Pending != "" || conv.Confirmed != 1 || len(restored.OutputFiles) != 1 {
					t.Fatal("already committed terminal result was not retained")
				}
			})
		}
	}
}

func TestCreativeStoreOutputLimitRoundTripAndValidation(t *testing.T) {
	s, c, op := newCreativeFaultFixture(t, "image", 4)
	if err := s.running("owner", op.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.accepted("owner", op.ID, "ack-four"); err != nil {
		t.Fatal(err)
	}
	files := []string{}
	for _, digit := range []string{"a", "b", "c", "d"} {
		files = append(files, "file-"+strings.Repeat(digit, 48))
	}
	if err := s.finish("owner", op.ID, "completed", "", files); err != nil {
		t.Fatal(err)
	}
	root := s.root
	s.close()
	reloaded, err := openCreativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.close()
	if restored := reloaded.turn("owner", op.ID); restored.RequestedN != 4 || len(restored.OutputFiles) != 4 {
		t.Fatal("image output limit or identities were not persisted")
	}
	for _, n := range []int{0, -1, 5} {
		if _, err := reloaded.reserve("owner", c.ID, "account", "bad-image", "fp-bad", "/v1/images/generations", "image", 1, nil, n); err == nil {
			t.Fatalf("accepted image count %d", n)
		}
	}
	if _, err := reloaded.reserve("owner", c.ID, "account", "bad-video", "fp-bad", "/v1/videos", "video", 1, nil, 2); err == nil {
		t.Fatal("video accepted multiple requested outputs")
	}
	video, err := reloaded.reserve("owner", c.ID, "account", "video", "fp-video", "/v1/videos", "video", 1, nil, 1)
	if err != nil || video.RequestedN != 1 {
		t.Fatal("video did not retain exactly one output")
	}
}

func TestCreativeStoreRejectsDamagedAssociationsBeforeRecovery(t *testing.T) {
	s, c, op := newCreativeFaultFixture(t, "image", 1)
	if err := s.running("owner", op.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.accepted("owner", op.ID, "ack-original"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(s.root, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	for name, damage := range map[string]func(*creativeState){
		"nil conversation":       func(st *creativeState) { st.Conversations[c.ID] = nil },
		"nil turn":               func(st *creativeState) { st.Turns[op.ID] = nil },
		"invalid native SID":     func(st *creativeState) { st.Conversations[c.ID].NativeSID = "not-a-uuid" },
		"missing pending":        func(st *creativeState) { st.Conversations[c.ID].Pending = "" },
		"orphan pending":         func(st *creativeState) { st.Conversations[c.ID].Pending = "mtu-" + strings.Repeat("e", 48) },
		"changed owner":          func(st *creativeState) { st.Turns[op.ID].Owner = "other" },
		"changed workspace":      func(st *creativeState) { st.Turns[op.ID].UpstreamBinding = "other" },
		"invalid state":          func(st *creativeState) { st.Turns[op.ID].State = "new-unrecognized-state" },
		"invalid count":          func(st *creativeState) { st.Turns[op.ID].RequestedN = 9 },
		"noncontiguous revision": func(st *creativeState) { st.Turns[op.ID].Revision = 2 },
		"changed previous":       func(st *creativeState) { st.Turns[op.ID].PreviousMessage = "foreign-ACK" },
		"lost last ACK":          func(st *creativeState) { st.Conversations[c.ID].LastMessage = "" },
		"reserved with ACK":      func(st *creativeState) { st.Turns[op.ID].State = "reserved" },
		"missing index":          func(st *creativeState) { delete(st.Idempotency, idempotencyHash("owner", "operation")) },
		"orphan index": func(st *creativeState) {
			st.Idempotency[idempotencyHash("owner", "operation")] = creativeIndex{Resource: "mtu-" + strings.Repeat("e", 48), Fingerprint: "fp-operation"}
		},
		"changed index fingerprint": func(st *creativeState) {
			st.Idempotency[idempotencyHash("owner", "operation")] = creativeIndex{Resource: op.ID, Fingerprint: "changed"}
		},
		"duplicate resource index": func(st *creativeState) {
			st.Idempotency[idempotencyHash("owner", "duplicate")] = creativeIndex{Resource: op.ID, Fingerprint: "fp-operation"}
		},
		"invalid output ID": func(st *creativeState) { st.Turns[op.ID].OutputFiles = []string{"../foreign"} },
		"invalid reference": func(st *creativeState) {
			st.Turns[op.ID].References = []creativeRef{{FileID: "foreign", SHA256: "bad", Mime: "video/mp4"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var state creativeState
			if err := json.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			damage(&state)
			broken, _ := json.Marshal(state)
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "state.json"), broken, 0600); err != nil {
				t.Fatal(err)
			}
			if store, err := openCreativeStore(root); err == nil {
				store.close()
				t.Fatal("damaged state was accepted")
			}
			// Invalid state must release its writer lock as well as fail closed.
			if err := os.WriteFile(filepath.Join(root, "state.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			fixed, err := openCreativeStore(root)
			if err != nil {
				t.Fatal("failed load leaked writer lock", err)
			}
			fixed.close()
		})
	}
}
