package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/convrecordtest"
	"github.com/lumenlanai/kite/wire"
)

// Raw fixtures are supplied only after the host obtains the account owner's
// consent. Missing corpus is an explicit unfinished gate, never a Skip or a
// synthetic replacement. DK5 / C2; full production backfill is separate C14.
func TestLegacyArchiveCorpus(t *testing.T) {
	const root = "../convproj/testdata/legacy-archives"
	raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		t.Fatal("authorized legacy corpus not supplied; DK5 §2 preparation only")
	}
	var manifest []struct {
		File, Vendor, ArchivedAt, SHA256, FirstText string
		Messages, Pairs                             int
		ToolUses                                    *int
		SourceFacts                                 convproj.LegacyFacts
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile("../../contracts/conv-record.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	codexBatches := map[bool]int{}
	for _, entry := range manifest {
		t.Run(entry.File, func(t *testing.T) {
			clean := filepath.ToSlash(filepath.Clean(entry.File))
			parts := strings.Split(clean, "/")
			if len(parts) != 2 || parts[1] == ".." {
				t.Fatal("invalid corpus path")
			}
			group := parts[0]
			if group != "claude" && group != "codex" && group != "termtext" {
				t.Fatal("invalid corpus group")
			}
			body, err := os.ReadFile(filepath.Join(root, clean))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(body)
			if hex.EncodeToString(sum[:]) != entry.SHA256 {
				t.Fatal("corpus digest mismatch")
			}
			ended, err := time.Parse("2006-01-02", entry.ArchivedAt)
			if err != nil {
				t.Fatal(err)
			}
			_, meta := jsonlToMarkdown(body, "legacy-fixture", true, len(body))
			if meta.Messages != entry.Messages {
				t.Fatalf("scrub message count: Go=%d manifest=%d", meta.Messages, entry.Messages)
			}
			a := newTestApp()
			a.archiveStore = &localArchiveStore{base: t.TempDir()}
			row := SessionArchive{ID: "fixture", SessionID: "legacy-fixture", AccountID: "corpus-owner", MachineID: "corpus-machine", Vendor: entry.Vendor,
				ArchivedAt: ended, Status: archiveStatusArchived, StorageStatus: archiveStored,
				KeyJSONL: archiveKey("corpus-owner", "corpus-machine", "legacy-fixture", archiveExtJSONL)}
			ctx := context.Background()
			if err = a.archiveRepo.Save(ctx, row); err != nil {
				t.Fatal(err)
			}
			if err = a.archiveStore.Put(ctx, row.KeyJSONL, body, "application/jsonl"); err != nil {
				t.Fatal(err)
			}
			a.backfillOneRecord(ctx, row)
			state, found, err := a.archiveRepo.(archiveRecordStore).ArchiveRecordState(ctx, row.ID)
			if err != nil || !found || state.State != wire.ConvRecordStateReady {
				projected, _ := a.recordFromLegacyArchive(row, body, meta)
				t.Fatalf("backfill source coverage: state=%s failure=%s projected=%v original=%v err=%v", state.State, state.Failure, convproj.LegacyRecordFacts(projected.Items).BodyCounts(), entry.SourceFacts.BodyCounts(), err)
			}
			record, err := a.loadSessionRecord(ctx, row)
			if err != nil || record.Schema != wire.ConvRecordSchema || record.Version != wire.ConvRecordVersion {
				t.Fatalf("legacy projection invalid: schema=%s version=%d err=%v", record.Schema, record.Version, err)
			}
			// XKG-C2 replaces the unlike Messages-total comparison. Python
			// computed these facts from the original, before any masking.
			source, err := convproj.LegacySourceFacts(body)
			if err != nil || source.Rows != entry.SourceFacts.Rows || source.BodyCounts() != entry.SourceFacts.BodyCounts() || !reflect.DeepEqual(source.Ignored, entry.SourceFacts.Ignored) {
				t.Fatalf("scrub changed source fact classification: got=%+v original=%+v err=%v", source, entry.SourceFacts, err)
			}
			got := convproj.LegacyRecordFacts(record.Items)
			if source.Other != 0 || got.BodyCounts() != entry.SourceFacts.BodyCounts() {
				t.Errorf("source fact coverage: projected=%v original=%v", got.BodyCounts(), entry.SourceFacts.BodyCounts())
			}
			if !convproj.LegacyArchiveCovers(body, record.Items) {
				t.Error("production legacy coverage check rejected the original source facts")
			}
			// DK3 @2 recognizes message bodies, not these metadata
			// rows; excludes attachment bytes. Turn/note items are the
			// derived lifecycle structure defined in , not body facts.
			for reason, n := range source.Ignored {
				citation := ""
				switch {
				case strings.HasPrefix(reason, "record:"):
					citation = "DK3@2 §3.4: metadata outside user/assistant blocks"
				case reason == "image-bytes", reason == "meta-user":
					citation = "DK3@2 §3.1: attachment bytes are not record bodies"
				case reason == "sidechain":
					citation = "DK3/C10-C12@4 C.6 S3: child records stay outside main body"
				case reason == "empty-text", reason == "synthetic-assistant", reason == "system-origin", reason == "interrupted", reason == "local-command", reason == "task-notification", reason == "compact-summary", reason == "transcript-only":
					citation = "DK3@2 §3.4: existing Claude native projection; lifecycle structure per §3.1"
				default:
					t.Fatalf("ignored source type lacks a design citation: %s", reason)
				}
				if got.Other != 0 {
					t.Fatalf("unprojected source type leaked a body item: %s", reason)
				}
				t.Logf("unprojected %s=%d: %s; other body projection=0", reason, n, citation)
			}
			t.Logf("source facts user/text/action/result/thinking/other=%v; rows=%d", got.BodyCounts(), source.Rows)
			if group == "termtext" && (record.Source != wire.ConvRecordSourceLegacyText || len(record.Items) != 1 || record.Items[0].Kind != wire.ConvKindText) {
				t.Fatal("terminal wrapper was not projected as its one text body")
			}

			if err := convrecordtest.Validate(schema, record); err != nil {
				t.Fatalf("schema: %v", err)
			}
			paired, actions := 0, 0
			for _, item := range record.Items {
				if item.Kind == wire.ConvKindAction {
					actions++
					if item.Result != nil {
						paired++
					}
				}
			}
			if group == "codex" {
				// Host ruling / XKR @2: these old normalized blocks have
				// no IDs; only original action presence/count is provable.
				if entry.ToolUses == nil {
					t.Fatal("Codex corpus missing original toolUses count")
				}
				if *entry.ToolUses <= 0 || actions != *entry.ToolUses || meta.ToolCalls != *entry.ToolUses {
					t.Fatalf("Codex actions=%d markdown tool calls=%d, original toolUses=%d", actions, meta.ToolCalls, *entry.ToolUses)
				}
				codexBatches[entry.ArchivedAt < "2026-08-24"]++
			} else if entry.Pairs > 0 && paired < entry.Pairs {
				t.Fatalf("tool results lost: paired=%d native=%d", paired, entry.Pairs)
			}
			var oldest []wire.ConvItem
			var before int64
			for page := 1; page <= len(record.Items)/60+2; page++ {
				web := fakeWebConn("corpus-owner", false)
				req := wire.ConvSnapshotRequest{SessionID: row.SessionID, Record: true, Limit: 60, BeforeSeq: before}
				a.handleWebCommandCtx("corpus-owner", "", "", web, mustFrame(t, wire.TypeConvSnapshotRequest, req))
				var snap wire.ConvSnapshot
				mcpCheck.NoError(t, nextConvTestFrame(t, web, wire.TypeConvSnapshot).Decode(&snap))
				if before > 0 && len(snap.Items) > 0 && snap.Items[len(snap.Items)-1].Seq >= before {
					t.Fatal("legacy page repeated IDs at or above its cursor")
				}
				oldest = slices.Concat(snap.Items, oldest)
				before = snap.OlderSeq
				if entry.File == "claude/01.jsonl" {
					mcpCheck.Equal(t, 0, len(snap.Items))
					mcpCheck.Equal(t, int64(0), before)
				}
				if before == 0 {
					break
				}
			}
			mcpCheck.Equal(t, int64(0), before, "legacy pagination reached the first page")
			mcpCheck.True(t, slices.EqualFunc(oldest, record.Items, func(a, b wire.ConvItem) bool { return a.ID == b.ID }), "full legacy ID sequence")
			if entry.FirstText != "" {
				i := slices.IndexFunc(oldest, func(item wire.ConvItem) bool {
					return item.Kind == "user" || group == "termtext" && item.Kind == "text"
				})
				if i < 0 || group == "termtext" && !strings.HasPrefix(oldest[i].Text, entry.FirstText) ||
					group != "termtext" && oldest[i].Text != entry.FirstText {
					t.Fatal("earliest legacy text differs from the source archive")
				}
			}
			counts[group]++
		})
	}
	for _, group := range []string{"claude", "codex", "termtext"} {
		if counts[group] < 5 {
			t.Errorf("%s corpus=%d, require5", group, counts[group])
		}
	}
	if codexBatches[true] < 2 || codexBatches[false] < 2 {
		t.Errorf("Codex before/after08-24=%v", codexBatches)
	}
}
