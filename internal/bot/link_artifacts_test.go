package bot

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/testutil"
)

// TestLinkArtifactsToMessage_UsesExactHistoryID covers the link that decides
// under which history row an upload is shown to the model on later turns. A
// row inserted after the user's own (a passive channel post) must not capture
// the attachment when the exact id is known.
func TestLinkArtifactsToMessage_UsesExactHistoryID(t *testing.T) {
	tests := []struct {
		name      string
		passExact bool
		wantOwn   bool
	}{
		{"exact id from insert", true, true},
		{"no id falls back to the latest row", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newV2PersistenceStore(t)
			userID := storage.PassthroughScopeID(transportTelegram, "555")
			bot := &Bot{logger: testutil.TestLogger(), msgRepo: store, artifactRepo: store}

			ownRow, err := store.AddMessageToHistoryReturningID(userID, storage.Message{Role: "user", Content: "photo"})
			require.NoError(t, err)
			laterRow, err := store.AddMessageToHistoryReturningID(userID, storage.Message{Role: "user", Content: "passive post"})
			require.NoError(t, err)
			artifactID, err := store.AddArtifact(storage.Artifact{
				UserID: userID, FileType: "image", FilePath: "p.jpg", FileSize: 1,
				MimeType: "image/jpeg", OriginalName: "photo.jpg", ContentHash: "h", State: "pending",
			})
			require.NoError(t, err)

			exact := int64(0)
			if tt.passExact {
				exact = ownRow
			}
			bot.linkArtifactsToMessage(userID, exact, []*files.ProcessedFile{{ArtifactID: &artifactID}}, bot.logger)

			got, err := store.GetArtifact(userID, artifactID)
			require.NoError(t, err)
			want := laterRow
			if tt.wantOwn {
				want = ownRow
			}
			assert.Equal(t, want, got.MessageID)
		})
	}
}
