package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/runixer/laplaced/internal/telegram"
)

// mockMessageSeq hands out unique Telegram message ids for the mock transport.
// Delivery persistence links every confirmed reply by transport identity
// (transport/chat/message id), so a constant id would collide with the previous
// turn on any database that outlives a single testbot run. Seeded from the
// clock so ids stay unique across runs on the same database as well.
var mockMessageSeq atomic.Int64

func init() {
	mockMessageSeq.Store(time.Now().Unix() % 1_000_000_000 * 1000)
}

func nextMockMessageID() int {
	return int(mockMessageSeq.Add(1))
}

// mockFileDownloader implements telegram.FileDownloader for testbot.
// It reads files from local disk instead of downloading from Telegram.
type mockFileDownloader struct {
	// voiceFilePath is set by --voice flag to override voice downloads
	voiceFilePath string
	// documentFilePath is set by --document flag to override document downloads
	documentFilePath string
	// photoFilePath is set by --photo flag to override photo downloads
	photoFilePath string
}

// DownloadFile simulates downloading a file from Telegram.
// For voice messages (file_id starting with "voice_"), it reads from the configured path.
func (m *mockFileDownloader) DownloadFile(ctx context.Context, fileID string) ([]byte, error) {
	// Check if this is a voice message mock
	if len(fileID) > 6 && fileID[:6] == "voice_" {
		if m.voiceFilePath == "" {
			return nil, fmt.Errorf("voice file requested but --voice not provided")
		}
		return os.ReadFile(m.voiceFilePath)
	}

	if strings.HasPrefix(fileID, "doc_") {
		if m.documentFilePath == "" {
			return nil, fmt.Errorf("document file requested but --document not provided")
		}
		return os.ReadFile(m.documentFilePath)
	}

	if strings.HasPrefix(fileID, "photo_") {
		if m.photoFilePath == "" {
			return nil, fmt.Errorf("photo file requested but --photo not provided")
		}
		return os.ReadFile(m.photoFilePath)
	}

	return []byte{}, fmt.Errorf("mock file downloader: only voice, document and photo files supported, got file_id: %s", fileID)
}

func (m *mockFileDownloader) DownloadFileWithLimit(ctx context.Context, fileID string, maxBytes int64) ([]byte, error) {
	data, err := m.DownloadFile(ctx, fileID)
	if err == nil && int64(len(data)) > maxBytes {
		return nil, telegram.ErrFileDownloadTooLarge
	}
	return data, err
}

// DownloadFileAsBase64 simulates downloading and base64-encoding a file.
func (m *mockFileDownloader) DownloadFileAsBase64(ctx context.Context, fileID string) (string, error) {
	data, err := m.DownloadFile(ctx, fileID)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// noOpBotAPI provides a no-op implementation of telegram.BotAPI for testbot.
// This eliminates the dependency on testutil.MockBotAPI in production code.
type noOpBotAPI struct {
	downloader telegram.FileDownloader // Optional: for file support
	// mediaOut, when set, receives every outgoing message, photo, video and
	// document, so a test run's deliverables can be inspected.
	mediaOut string
	seq      atomic.Int64
}

// capture writes one outgoing item to mediaOut (no-op when unset). Files are
// numbered in send order: 001-photo-generated.png, 002-text.html, ...
func (n *noOpBotAPI) capture(kind, name string, data []byte) {
	if n.mediaOut == "" || len(data) == 0 {
		return
	}
	if name == "" {
		name = kind
	}
	path := filepath.Join(n.mediaOut, fmt.Sprintf("%03d-%s-%s", n.seq.Add(1), kind, filepath.Base(name)))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "media-out: %v\n", err)
	}
}

// GetFile returns a mock file info. If downloader is set, it delegates to it.
func (n *noOpBotAPI) GetFile(ctx context.Context, req telegram.GetFileRequest) (*telegram.File, error) {
	return &telegram.File{FileID: req.FileID}, nil
}

// GetDownloader returns the file downloader for mock API.
func (n *noOpBotAPI) GetDownloader() telegram.FileDownloader {
	return n.downloader
}

// SetDownloader sets the file downloader for mock API.
func (n *noOpBotAPI) SetDownloader(d telegram.FileDownloader) {
	n.downloader = d
}

// SendMessage is a no-op for testbot (returns a mock message).
func (n *noOpBotAPI) SendMessage(ctx context.Context, req telegram.SendMessageRequest) (*telegram.Message, error) {
	n.capture("text", "message.html", []byte(req.Text))
	return &telegram.Message{MessageID: nextMockMessageID()}, nil
}

// SendRichMessage is a no-op for testbot (returns a mock message).
func (n *noOpBotAPI) SendRichMessage(ctx context.Context, req telegram.SendRichMessageRequest) (*telegram.Message, error) {
	if body, err := json.MarshalIndent(req, "", "  "); err == nil {
		n.capture("rich", "message.json", body)
	}
	for _, a := range req.Attachments {
		n.capture("rich-attachment", a.Filename, a.Data)
	}
	return &telegram.Message{MessageID: nextMockMessageID()}, nil
}

// SendRichMessageDraft is a no-op for testbot.
func (n *noOpBotAPI) SendRichMessageDraft(ctx context.Context, req telegram.SendRichMessageDraftRequest) error {
	return nil
}

// EditMessageText is a no-op for testbot.
func (n *noOpBotAPI) EditMessageText(ctx context.Context, req telegram.EditMessageTextRequest) (*telegram.Message, error) {
	return &telegram.Message{MessageID: req.MessageID}, nil
}

// SendPhoto is a no-op for testbot.
func (n *noOpBotAPI) SendPhoto(ctx context.Context, req telegram.SendPhotoRequest) (*telegram.Message, error) {
	n.capture("photo", req.PhotoFilename, req.PhotoData)
	return &telegram.Message{MessageID: nextMockMessageID()}, nil
}

// SendDocument is a no-op for testbot.
func (n *noOpBotAPI) SendDocument(ctx context.Context, req telegram.SendDocumentRequest) (*telegram.Message, error) {
	n.capture("document", req.Filename, req.Data)
	return &telegram.Message{MessageID: nextMockMessageID()}, nil
}

// SendVideo is a no-op for testbot.
func (n *noOpBotAPI) SendVideo(ctx context.Context, req telegram.SendVideoRequest) (*telegram.Message, error) {
	n.capture("video", req.Filename, req.Data)
	return &telegram.Message{MessageID: nextMockMessageID()}, nil
}

// SendMediaGroup is a no-op for testbot.
func (n *noOpBotAPI) SendMediaGroup(ctx context.Context, req telegram.SendMediaGroupRequest) ([]telegram.Message, error) {
	for _, m := range req.Media {
		n.capture("photo", m.Filename, m.Data)
	}
	return []telegram.Message{{MessageID: nextMockMessageID()}}, nil
}

// SendMediaGroupDocuments is a no-op for testbot.
func (n *noOpBotAPI) SendMediaGroupDocuments(ctx context.Context, req telegram.SendMediaGroupDocumentsRequest) ([]telegram.Message, error) {
	for _, m := range req.Media {
		n.capture("document", m.Filename, m.Data)
	}
	return []telegram.Message{{MessageID: nextMockMessageID()}}, nil
}

// SetMyCommands is a no-op for testbot (no Telegram commands needed).
func (n *noOpBotAPI) SetMyCommands(ctx context.Context, req telegram.SetMyCommandsRequest) error {
	return nil
}

// SetWebhook is a no-op for testbot (no webhook needed).
func (n *noOpBotAPI) SetWebhook(ctx context.Context, req telegram.SetWebhookRequest) error {
	return nil
}

// SendChatAction is a no-op for testbot.
func (n *noOpBotAPI) SendChatAction(ctx context.Context, req telegram.SendChatActionRequest) error {
	return nil
}

// SetMessageReaction is a no-op for testbot.
func (n *noOpBotAPI) SetMessageReaction(ctx context.Context, req telegram.SetMessageReactionRequest) error {
	return nil
}

// GetUpdates is a no-op for testbot (returns no updates).
func (n *noOpBotAPI) GetUpdates(ctx context.Context, req telegram.GetUpdatesRequest) ([]telegram.Update, error) {
	return []telegram.Update{}, nil
}

// GetToken returns a placeholder token for testbot.
func (n *noOpBotAPI) GetToken() string {
	return "testbot_token"
}
