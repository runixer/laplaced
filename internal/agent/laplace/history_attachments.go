package laplace

import (
	"fmt"
	"strings"

	"github.com/runixer/laplaced/internal/storage"
)

// maxAttachmentNameRunes bounds a filename inside a history marker. The name
// comes from the upload, so it is also stripped of line breaks below.
const maxAttachmentNameRunes = 80

// loadHistoryAttachments returns the files the user attached to earlier
// messages of the active session, keyed by history message id.
//
// History rows store only the text of a user message, so once a photo stops
// being the current attachment the model has no handle on it: a follow-up such
// as "redo it, but keep the original building" ran generate_image without the
// photo and drew a different building. The ids come from the artifacts table
// (linked by message id and filtered by user), never from message text, so
// they are safe to add to the tool allowlist.
//
// The last user row is the current message; its files already ride as
// <current_artifacts> and are passed to tools automatically.
func (l *Laplace) loadHistoryAttachments(userID storage.ScopeID, history []storage.Message) map[int64][]storage.Artifact {
	if l.artifactRepo == nil || len(history) == 0 {
		return nil
	}
	rows := history
	if last := rows[len(rows)-1]; last.Role == "user" {
		rows = rows[:len(rows)-1]
	}
	var messageIDs []int64
	for _, m := range rows {
		if m.Role == "user" && m.ID > 0 {
			messageIDs = append(messageIDs, m.ID)
		}
	}
	if len(messageIDs) == 0 {
		return nil
	}

	artifacts, err := l.artifactRepo.GetArtifactsByMessageIDs(userID, messageIDs)
	if err != nil {
		l.logger.Warn("failed to load session attachments", "error", err)
		return nil
	}
	byMessage := make(map[int64][]storage.Artifact)
	for _, a := range artifacts {
		if a.UserID != userID || historyAttachmentIcon(a.FileType) == "" {
			continue
		}
		byMessage[a.MessageID] = append(byMessage[a.MessageID], a)
	}
	if len(byMessage) == 0 {
		return nil
	}
	return byMessage
}

// historyAttachmentIcon picks the marker icon for a file type, or "" for
// types that get no marker. The icons deliberately differ from the
// 📷/🎤/🎥/📎 set that the system prompt reserves for the CURRENT message, so
// an earlier photo is never read as the one to act on now.
//
// Only types a tool can work with get a marker. Voice, audio and video notes
// accompany most messages of voice-first users and are already transcribed in
// the reply; animations and any other type are skipped as well.
func historyAttachmentIcon(fileType string) string {
	switch fileType {
	case "image":
		return "🖼"
	case "pdf", "document":
		return "📄"
	case "video":
		return "🎞"
	default:
		return ""
	}
}

// withHistoryAttachmentMarkers appends one "🖼 name (artifact:N)" line per
// attachment to a user history row. A reference already present in the text
// (text documents store their own marker at ingest) is not repeated.
//
// Lines follow artifact id order, which is not guaranteed to be the order of
// photos in an album (files are saved as their downloads finish, and a
// re-sent file keeps its original id), so no ordinal is shown.
func withHistoryAttachmentMarkers(content string, attachments []storage.Artifact) string {
	if len(attachments) == 0 {
		return content
	}
	var sb strings.Builder
	sb.WriteString(content)
	for _, a := range attachments {
		ref := fmt.Sprintf("(artifact:%d)", a.ID)
		if strings.Contains(content, ref) {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "%s %s %s", historyAttachmentIcon(a.FileType), attachmentDisplayName(a), ref)
	}
	return sb.String()
}

// attachmentDisplayName returns a single-line, bounded filename.
func attachmentDisplayName(a storage.Artifact) string {
	name := strings.Join(strings.Fields(a.OriginalName), " ")
	if name == "" {
		name = a.FileType
	}
	if r := []rune(name); len(r) > maxAttachmentNameRunes {
		name = string(r[:maxAttachmentNameRunes]) + "…"
	}
	return name
}
