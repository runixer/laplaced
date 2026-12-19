package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runixer/laplaced/internal/telegram"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoOpBotAPI(t *testing.T) {
	api := &noOpBotAPI{}
	ctx := context.Background()

	t.Run("SendMessage returns mock message", func(t *testing.T) {
		req := telegram.SendMessageRequest{
			ChatID: 123,
			Text:   "test message",
		}
		msg, err := api.SendMessage(ctx, req)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Positive(t, msg.MessageID)

		// Every send gets a fresh transport identity: delivery persistence
		// rejects a message id that is already linked to another reply.
		again, err := api.SendMessage(ctx, req)
		require.NoError(t, err)
		assert.Greater(t, again.MessageID, msg.MessageID)
	})

	t.Run("SetMyCommands no error", func(t *testing.T) {
		req := telegram.SetMyCommandsRequest{
			Commands: []telegram.BotCommand{},
		}
		err := api.SetMyCommands(ctx, req)
		assert.NoError(t, err)
	})

	t.Run("SetWebhook no error", func(t *testing.T) {
		req := telegram.SetWebhookRequest{
			URL: "https://example.com/webhook",
		}
		err := api.SetWebhook(ctx, req)
		assert.NoError(t, err)
	})

	t.Run("SendChatAction no error", func(t *testing.T) {
		req := telegram.SendChatActionRequest{
			ChatID: 123,
			Action: "typing",
		}
		err := api.SendChatAction(ctx, req)
		assert.NoError(t, err)
	})

	t.Run("GetFile returns file info", func(t *testing.T) {
		req := telegram.GetFileRequest{
			FileID: "test_file_id",
		}
		file, err := api.GetFile(ctx, req)
		require.NoError(t, err)
		assert.NotNil(t, file)
		assert.Equal(t, "test_file_id", file.FileID)
	})

	t.Run("SetMessageReaction no error", func(t *testing.T) {
		req := telegram.SetMessageReactionRequest{
			ChatID:    123,
			MessageID: 456,
		}
		err := api.SetMessageReaction(ctx, req)
		assert.NoError(t, err)
	})

	t.Run("GetUpdates returns empty", func(t *testing.T) {
		req := telegram.GetUpdatesRequest{
			Offset: 0,
			Limit:  100,
		}
		updates, err := api.GetUpdates(ctx, req)
		require.NoError(t, err)
		assert.NotNil(t, updates)
		assert.Empty(t, updates)
	})

	t.Run("GetToken returns placeholder", func(t *testing.T) {
		token := api.GetToken()
		assert.Equal(t, "testbot_token", token)
	})
}

func TestMockFileDownloader_Photo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "photo.jpg")
	require.NoError(t, os.WriteFile(path, []byte("jpeg-bytes"), 0o600))

	tests := []struct {
		name    string
		d       *mockFileDownloader
		want    string
		wantErr bool
	}{
		{"photo served from --photo path", &mockFileDownloader{photoFilePath: path}, "jpeg-bytes", false},
		{"photo without --photo fails", &mockFileDownloader{}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.d.DownloadFile(context.Background(), "photo_test123")
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

func TestNoOpBotAPI_MediaOut(t *testing.T) {
	ctx := context.Background()

	t.Run("saves outgoing items in send order", func(t *testing.T) {
		dir := t.TempDir()
		api := &noOpBotAPI{mediaOut: dir}
		_, err := api.SendMessage(ctx, telegram.SendMessageRequest{Text: "hello"})
		require.NoError(t, err)
		_, err = api.SendPhoto(ctx, telegram.SendPhotoRequest{PhotoData: []byte("png"), PhotoFilename: "generated.png"})
		require.NoError(t, err)
		_, err = api.SendVideo(ctx, telegram.SendVideoRequest{Data: []byte("mp4"), Filename: "clip.mp4"})
		require.NoError(t, err)

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assert.Equal(t, []string{"001-text-message.html", "002-photo-generated.png", "003-video-clip.mp4"}, names)
		data, err := os.ReadFile(filepath.Join(dir, "002-photo-generated.png"))
		require.NoError(t, err)
		assert.Equal(t, "png", string(data))
	})

	t.Run("writes nothing when unset", func(t *testing.T) {
		api := &noOpBotAPI{}
		_, err := api.SendPhoto(ctx, telegram.SendPhotoRequest{PhotoData: []byte("png")})
		assert.NoError(t, err)
	})
}
