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
	Use:   "send [--voice <file> | --document <file>] [message]",
	Short: "Send a test message to the bot",
	Long: `Send a test message through the bot pipeline without Telegram integration.
This is useful for testing prompts, RAG retrieval, and fact extraction.

With --voice flag, sends a voice/audio file for transcription testing.
With --document flag, sends a text document (as if attached in Telegram).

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
		if voicePath != "" && documentPath != "" {
			return fmt.Errorf("--voice and --document are mutually exclusive")
		}

		opts := getOptions(cmd)
		userID := opts.userID
		scope := getUserID(cmd)

		// Create context with signal handling for graceful shutdown
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		var resultText string
		var resultErr error

		if voicePath != "" || documentPath != "" {
			// Send a message with a file through the full pipeline
			maxWait := mustGetDuration(cmd, "max-wait")
			resultText, resultErr = sendFileMessage(ctx, tb, userID, voicePath, documentPath, args, maxWait)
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
			if voicePath != "" || documentPath != "" {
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

// sendFileMessage sends a voice message (voicePath) or a document
// (documentPath) through the bot pipeline and waits up to maxWait for the
// assistant reply to land in history.
func sendFileMessage(ctx context.Context, tb *testBot, tgID int64, voicePath, documentPath string, textArgs []string, maxWait time.Duration) (string, error) {
	filePath := voicePath
	if documentPath != "" {
		filePath = documentPath
	}
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to stat file: %w", err)
	}

	// Build message text (optional caption from args)
	messageText := ""
	if len(textArgs) > 0 {
		messageText = strings.Join(textArgs, " ")
	}

	// Create mock downloader for this test
	downloader := &mockFileDownloader{voiceFilePath: voicePath, documentFilePath: documentPath}

	// Create fileProcessor with mock downloader
	translator, err := i18n.NewTranslator(tb.cfg.Bot.Language)
	if err != nil {
		return "", fmt.Errorf("failed to create translator: %w", err)
	}
	fileProcessor := files.NewProcessor(downloader, translator, tb.cfg.Bot.Language, tb.logger)
	fileProcessor.SetMinVoiceDurationSec(tb.cfg.Artifacts.MinVoiceDurationSeconds)
	fileProcessor.SetMaxFileSize(tb.cfg.Telegram.GetMaxDownloadBytes())
	fileProcessor.SetMaxInlineTextChars(tb.cfg.Artifacts.GetMaxInlineTextChars())

	// Set custom file processor
	tb.bot.SetFileProcessor(fileProcessor)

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
	if documentPath != "" {
		// Telegram reports a bare media type; drop parameters like charset.
		mimeType, _, err := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(documentPath)))
		if err != nil || mimeType == "" {
			mimeType = "text/plain"
		}
		msg.Document = &telegram.Document{
			FileID:   "doc_test123", // Special ID for mock downloader
			FileName: filepath.Base(documentPath),
			MimeType: mimeType,
			FileSize: fileInfo.Size(),
		}
	} else {
		msg.Voice = &telegram.Voice{
			FileID:   "voice_test123", // Special ID for mock downloader
			Duration: 3,               // Will be updated if we can parse the file
			MimeType: "audio/ogg",
			FileSize: fileInfo.Size(),
		}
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
	sendCmd.Flags().Duration("max-wait", 2*time.Minute, "Maximum time to wait for the reply to a --voice or --document message")

	rootCmd.AddCommand(sendCmd)
}
