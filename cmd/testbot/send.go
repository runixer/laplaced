package main

import (
	"context"
	"fmt"
	"mime"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/runixer/laplaced/internal/storage"

	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/telegram"
	"github.com/spf13/cobra"
)

var sendCmd = &cobra.Command{
	Use:   "send [--voice <file> | --document <file> | --photo <file> | --pipeline] [message]",
	Short: "Send a test message to the bot",
	Long: `Send a test message through the bot pipeline without Telegram integration.
This is useful for testing prompts, RAG retrieval, and fact extraction.

With --voice flag, sends a voice/audio file for transcription testing.
With --document flag, sends a text document (as if attached in Telegram).
With --photo flag, sends an image as a Telegram photo (the text becomes its caption).
With --pipeline, a text-only message also goes through the full message pipeline
(grouping, tools, media delivery) instead of the direct test path.
--media-out <dir> saves everything the bot sends (text, rich JSON, photos,
videos, documents) into the directory, numbered in send order.

Examples:
  testbot send "What is 2+2?"
  testbot send "My name is Alice" --check-response "Alice"
  testbot send --voice data/sample/short_voice_message.ogg
  testbot send --document notes.txt "what is in this file?"`,
	RunE: func(cmd *cobra.Command, args []string) error {
		tb := getTestBot(cmd)
		if tb == nil {
			return fmt.Errorf("testbot not initialized")
		}

		// Get flag values
		checkResponse := mustGetString(cmd, "check-response")
		checkTopics := mustGetInt(cmd, "check-topics")
		processSession := mustGetBool(cmd, "process-session")
		outputFormat := mustGetString(cmd, "output")
		voicePath := mustGetString(cmd, "voice")
		documentPath := mustGetString(cmd, "document")
		photoPath := mustGetString(cmd, "photo")
		pipeline := mustGetBool(cmd, "pipeline")
		set := 0
		for _, p := range []string{voicePath, documentPath, photoPath} {
			if p != "" {
				set++
			}
		}
		if set > 1 {
			return fmt.Errorf("--voice, --document and --photo are mutually exclusive")
		}
		if mediaOut := mustGetString(cmd, "media-out"); mediaOut != "" {
			if err := os.MkdirAll(mediaOut, 0o700); err != nil {
				return fmt.Errorf("failed to create --media-out dir: %w", err)
			}
			tb.api.mediaOut = mediaOut
		}

		opts := getOptions(cmd)
		userID := opts.userID
		scope := getUserID(cmd)

		// Create context with signal handling for graceful shutdown
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		var resultText string
		var resultErr error

		if set > 0 || pipeline {
			// Send through the full pipeline (files, or text with --pipeline)
			if set == 0 && len(args) == 0 {
				return fmt.Errorf("message text required with --pipeline")
			}
			maxWait := mustGetDuration(cmd, "max-wait")
			resultText, resultErr = sendPipelineMessage(ctx, tb, userID, pipelineFiles{voice: voicePath, document: documentPath, photo: photoPath}, args, maxWait)
		} else {
			// Send text message
			if len(args) == 0 {
				return fmt.Errorf("message text required when no --voice or --document is given")
			}
			message := strings.Join(args, " ")
			result, err := tb.bot.SendTestMessage(ctx, scope, message, true)
			if err != nil {
				return fmt.Errorf("failed to send message: %w", err)
			}
			resultText = result.Response
			resultErr = err
		}

		if resultErr != nil {
			return fmt.Errorf("failed to send message: %w", resultErr)
		}

		// Check assertions
		var failures []string

		if checkResponse != "" && !strings.Contains(strings.ToLower(resultText), strings.ToLower(checkResponse)) {
			failures = append(failures, fmt.Sprintf("response does not contain %q (case-insensitive)", checkResponse))
		}

		// Check topics
		if checkTopics >= 0 {
			topics, err := tb.store.GetTopics(scope)
			if err != nil {
				return fmt.Errorf("failed to get topics: %w", err)
			}
			if len(topics) != checkTopics {
				failures = append(failures, fmt.Sprintf("expected %d topics, got %d", checkTopics, len(topics)))
			}
		}

		// Process session if requested
		if processSession {
			count, err := tb.bot.ForceCloseSession(ctx, scope)
			if err != nil {
				return fmt.Errorf("failed to process session: %w", err)
			}
			if count > 0 {
				fmt.Fprintf(os.Stderr, "Processed session: %d messages archived\n", count)
			}
		}

		// Output results
		if outputFormat == "json" {
			// For file messages, create a minimal result
			if set > 0 || pipeline {
				result := &rag.TestMessageResult{
					Response:    resultText,
					TimingTotal: time.Since(time.Now()),
				}
				return outputJSON(result, failures)
			}
			// For text messages, create result from response text
			result := &rag.TestMessageResult{
				Response: resultText,
			}
			return outputJSON(result, failures)
		}
		// Text output
		fmt.Printf("Response:\n%s\n", resultText)
		if len(failures) > 0 {
			fmt.Printf("\nFailures:\n")
			for _, f := range failures {
				fmt.Printf("  - %s\n", f)
			}
		}
		return nil
	},
}

// pipelineFiles holds at most one attachment for sendPipelineMessage.
type pipelineFiles struct {
	voice, document, photo string
}

// sendPipelineMessage sends a message, with an optional voice, document or
// photo attachment, through the bot pipeline and waits up to maxWait for the
// assistant reply to land in history.
func sendPipelineMessage(ctx context.Context, tb *testBot, tgID int64, f pipelineFiles, textArgs []string, maxWait time.Duration) (string, error) {
	var fileSize int64
	if filePath := f.voice + f.document + f.photo; filePath != "" {
		fileInfo, err := os.Stat(filePath)
		if err != nil {
			return "", fmt.Errorf("failed to stat file: %w", err)
		}
		fileSize = fileInfo.Size()
	}

	// Build message text (optional caption from args)
	messageText := ""
	if len(textArgs) > 0 {
		messageText = strings.Join(textArgs, " ")
	}

	// Create mock downloader for this test
	downloader := &mockFileDownloader{voiceFilePath: f.voice, documentFilePath: f.document, photoFilePath: f.photo}

	// Create fileProcessor with mock downloader
	translator, err := i18n.NewTranslator(tb.cfg.Bot.Language)
	if err != nil {
		return "", fmt.Errorf("failed to create translator: %w", err)
	}
	fileProcessor := files.NewProcessor(downloader, translator, tb.cfg.Bot.Language, tb.logger)
	fileProcessor.SetMinVoiceDurationSec(tb.cfg.Artifacts.MinVoiceDurationSeconds)
	fileProcessor.SetMaxFileSize(tb.cfg.Telegram.GetMaxDownloadBytes())
	fileProcessor.SetMaxInlineTextChars(tb.cfg.Artifacts.GetMaxInlineTextChars())

	// Set custom file processor; uploads are saved as artifacts like in the bot
	tb.bot.SetFileProcessor(fileProcessor)
	if tb.fileHandler != nil {
		tb.bot.SetFileHandler(tb.fileHandler)
	}

	// Create mock message
	msg := &telegram.Message{
		MessageID: nextMockMessageID(),
		From: &telegram.User{
			ID:        tgID,
			IsBot:     false,
			FirstName: "Test",
			Username:  "testuser",
		},
		Chat: &telegram.Chat{
			ID:   tgID,
			Type: "private",
		},
		Date:    int(time.Now().Unix()),
		Text:    messageText,
		Caption: messageText,
	}
	switch {
	case f.document != "":
		// Telegram reports a bare media type; drop parameters like charset.
		mimeType, _, err := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(f.document)))
		if err != nil || mimeType == "" {
			mimeType = "text/plain"
		}
		msg.Text = ""
		msg.Document = &telegram.Document{
			FileID:   "doc_test123", // Special ID for mock downloader
			FileName: filepath.Base(f.document),
			MimeType: mimeType,
			FileSize: fileSize,
		}
	case f.voice != "":
		msg.Text = ""
		msg.Voice = &telegram.Voice{
			FileID:   "voice_test123", // Special ID for mock downloader
			Duration: 3,               // Will be updated if we can parse the file
			MimeType: "audio/ogg",
			FileSize: fileSize,
		}
	case f.photo != "":
		msg.Text = ""
		msg.Photo = []telegram.PhotoSize{{
			FileID:       "photo_test123", // Special ID for mock downloader
			FileUniqueID: "photo_test123",
			Width:        1024,
			Height:       1024,
			FileSize:     fileSize,
		}}
	default:
		msg.Caption = ""
	}

	// Create update
	update := &telegram.Update{
		UpdateID: 1,
		Message:  msg,
	}

	// Remember the newest assistant reply before sending so an older reply in the
	// same DB is never mistaken for the answer to this message.
	scope := storage.PassthroughScopeID("telegram", strconv.FormatInt(tgID, 10))
	baseline, err := lastAssistantMessageID(tb, scope)
	if err != nil {
		return "", err
	}

	// ProcessUpdateAsync returns immediately; the reply lands in history when the
	// pipeline (transcription, RAG, tools, LLM) finishes. Poll until then.
	tb.bot.ProcessUpdateAsync(ctx, update, "testbot")

	deadline := time.Now().Add(maxWait)
	for {
		if content, id, err := lastAssistantMessage(tb, scope); err != nil {
			return "", err
		} else if id > baseline {
			return content, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("no response found in history after %s (use --max-wait to wait longer)", maxWait)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// lastAssistantMessageID returns the id of the newest assistant message for the
// scope, or 0 when there is none.
func lastAssistantMessageID(tb *testBot, scope storage.ScopeID) (int64, error) {
	_, id, err := lastAssistantMessage(tb, scope)
	return id, err
}

// lastAssistantMessage returns the newest assistant message (content, id) for
// the scope; id is 0 when there is none.
func lastAssistantMessage(tb *testBot, scope storage.ScopeID) (string, int64, error) {
	messages, err := tb.store.GetRecentHistory(scope, 10)
	if err != nil {
		return "", 0, fmt.Errorf("failed to get history: %w", err)
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return messages[i].Content, messages[i].ID, nil
		}
	}
	return "", 0, nil
}

func init() {
	sendCmd.Flags().String("check-response", "", "Check response contains substring")
	sendCmd.Flags().Int("check-topics", -1, "Check topic count")
	sendCmd.Flags().Bool("process-session", false, "Force process session after message")
	sendCmd.Flags().String("output", "text", "Output format: text, json")
	sendCmd.Flags().String("voice", "", "Path to voice/audio file to send (for testing audio transcription)")
	sendCmd.Flags().String("document", "", "Path to a text document to send as a Telegram attachment")
	sendCmd.Flags().String("photo", "", "Path to an image to send as a Telegram photo (message text becomes its caption)")
	sendCmd.Flags().Bool("pipeline", false, "Send a text-only message through the full message pipeline")
	sendCmd.Flags().String("media-out", "", "Directory to save everything the bot sends (text, rich JSON, photos, videos, documents)")
	sendCmd.Flags().Duration("max-wait", 2*time.Minute, "Maximum time to wait for a reply sent through the pipeline (--voice, --document, --photo, --pipeline)")

	rootCmd.AddCommand(sendCmd)
}
