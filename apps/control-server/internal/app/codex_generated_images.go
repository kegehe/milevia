package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The extension and its enclosing exec output each include the image in the
// rollout, so look far enough back for both to contain a max-sized image.
const codexImageRolloutTail = 32 << 20

type codexGeneratedImages struct {
	home     string
	launched time.Time
	thread   uuid.UUID
	seen     map[string]bool
}

func (images *codexGeneratedImages) setThread(id string) {
	if thread, err := uuid.Parse(id); err == nil && images.thread == uuid.Nil {
		images.thread = thread
	}
}

// codex exec --json reports the tool name but omits the extension result.
// The local rollout records the saved image for the same thread and launch.
func (images *codexGeneratedImages) capture(ctx context.Context, sink AgentRunSink) bool {
	if images.thread == uuid.Nil {
		return false
	}
	name, err := findLocalCodexRollout(ctx, images.home, codexRolloutPatterns(images.thread))
	if err != nil {
		return false
	}
	chunk, err := readLocalCodexRollout(images.home, name, 0, codexImageRolloutTail)
	if err != nil {
		return false
	}
	home, err := os.OpenRoot(images.home)
	if err != nil {
		return false
	}
	defer home.Close()
	thread := images.thread.String()
	dir := filepath.Join("generated_images", thread)
	if info, err := home.Lstat(dir); err != nil || !info.IsDir() {
		return false
	}
	root, err := home.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()

	saved := false
	for line := range bytes.SplitSeq(chunk.lines, []byte{'\n'}) {
		if ctx.Err() != nil {
			break
		}
		if !bytes.Contains(line, []byte(`"image_gen.generation"`)) {
			continue
		}
		var record struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
			Payload   struct {
				Type     string `json:"type"`
				ThreadID string `json:"thread_id"`
				Item     struct {
					Type      string `json:"type"`
					Kind      string `json:"kind"`
					ID        string `json:"id"`
					Status    string `json:"status"`
					SavedPath string `json:"savedPath"`
				} `json:"item"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "event_msg" || record.Timestamp.Before(images.launched) {
			continue
		}
		item := record.Payload.Item
		if record.Payload.Type != "item_completed" || record.Payload.ThreadID != thread || item.Type != "Extension" || item.Kind != "image_gen.generation" || item.Status != "completed" || item.ID == "" {
			continue
		}
		filename, err := filepath.Rel(filepath.Join(images.home, dir), item.SavedPath)
		if err != nil || !filepath.IsLocal(filename) || filepath.Base(filename) != filename || strings.TrimSuffix(filename, filepath.Ext(filename)) != item.ID || images.seen[filename] {
			continue
		}
		if image, ok := readCodexGeneratedImage(root, filename); ok {
			mediaOutputs{{images: []inlineImage{image}}}.emit(sink)
			if images.seen == nil {
				images.seen = make(map[string]bool)
			}
			images.seen[filename] = true
			saved = true
		}
	}
	return saved
}

func readCodexGeneratedImage(root *os.Root, filename string) (inlineImage, bool) {
	info, err := root.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxInlineMedia {
		return inlineImage{}, false
	}
	file, err := root.Open(filename)
	if err != nil {
		return inlineImage{}, false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxInlineMedia+1))
	if err != nil || len(data) > maxInlineMedia {
		return inlineImage{}, false
	}
	mime := http.DetectContentType(data)
	return inlineImage{mime: mime, data: data}, nativeImageMediaType(mime)
}
