package stories

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/victorrbravo/stories-service/database"
	"github.com/victorrbravo/stories-service/pkg/utils"
	"github.com/victorrbravo/stories-service/types"
)

const (
	museBaseURL   = "https://api.meta.ai/v1"
	museFilesPath = "/files"
	museRespPath  = "/responses"
	// muse-spark-1.3 is the cheapest Muse model that accepts an input_file,
	// including uploaded video.
	museModel = "muse-spark-1.3"
	// Uploaded files are auto-deleted after this many seconds (1 hour is the
	// minimum the API accepts).
	museUploadExpirySeconds = "3600"
)

const uploadExpirySeconds = "3600"

type UploadedFile struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Filename string `json:"filename,omitempty"`
}

type MuseResponse struct {
	Summary         string   `json:"summary"`
	AssociatedWords []string `json:"associated_words"`
}

type museUploadedFile struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type museAPIResponse struct {
	Output []struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}

func MuseQuestion(order string, query *database.IQuery, question string) (string, error) {
	var cleanJSON string
	handler, err := Unmarshall[SuggestAction]([]byte(order))
	if err != nil {
		log.Println("error MuseQuestion unmarshalling")
		return cleanJSON, err
	}
	if !types.IsNil(handler.Question) {
		question = handler.Question.String()
	}
	if handler.ImageID.IsEmpty() {
		log.Println("image id is empty")
		return cleanJSON, errors.New("image id is empty")
	}

	apiKey := os.Getenv("MUSE_API_KEY")
	if apiKey == "" {
		return cleanJSON, errors.New("MUSE_API_KEY is not set")
	}

	imagePath, err := utils.DownloadFromS3(bucketName, handler.ImageID.String())
	if err != nil {
		log.Println("error MuseQuestion download from S3 error", err)
		return cleanJSON, err
	}
	log.Println("imagePath", imagePath)

	ctx := context.Background()

	mp4Path, err := convertMovToMp4(imagePath)
	if err != nil {
		log.Println("error MuseQuestion converting to mp4", err)
		return cleanJSON, err
	}

	uploaded, err := uploadVideo(apiKey, mp4Path)
	if err != nil {
		log.Println("error MuseQuestion uploading file", err)
		return cleanJSON, err
	}
	log.Printf("muse file id %s (status %s)", uploaded.ID, uploaded.Status)

	payload := map[string]any{
		"model": museModel,
		"input": []any{
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": question},
					map[string]any{"type": "input_file", "file_id": uploaded.ID},
				},
			},
		},
	}

	text, err := museCall(ctx, apiKey, payload)
	if err != nil {
		return cleanJSON, err
	}

	cleanJSON = museCleanJSON(text)

	var museResponse MuseResponse
	if err = json.Unmarshal([]byte(cleanJSON), &museResponse); err != nil {
		return cleanJSON, err
	}

	fmt.Println("--- Analysis Results ---")
	fmt.Println(museResponse)
	return cleanJSON, nil
}

// museCall posts payload to POST /v1/responses and joins all output_text parts.
func museCall(ctx context.Context, apiKey string, payload map[string]any) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, museBaseURL+museRespPath, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("calling Muse API: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Muse API error (%s): %s", resp.Status, respBody)
	}

	var result museAPIResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("invalid Muse API response: %s", respBody)
	}

	var texts []string
	for _, item := range result.Output {
		for _, c := range item.Content {
			if c.Type == "output_text" {
				texts = append(texts, c.Text)
			}
		}
	}
	if len(texts) == 0 {
		return "", fmt.Errorf("empty Muse API response: %s", respBody)
	}
	return strings.Join(texts, "\n"), nil
}

// museCleanJSON strips markdown fences and trims prose outside the outermost JSON object.
func museCleanJSON(text string) string {
	s := strings.TrimSpace(text)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	if start, end := strings.Index(s, "{"), strings.LastIndex(s, "}"); start >= 0 && end > start {
		s = s[start : end+1]
	}
	return s
}

const apiBaseURL = "https://api.meta.ai/v1"

// convertMovToMp4 remuxes a QuickTime .mov file into .mp4 using ffmpeg stream
// copy (no re-encoding). If the input is already .mp4 (or any other extension)
// the original path is returned unchanged. The output file is written next to
// the input with the same basename and a .mp4 extension.
func convertMovToMp4(path string) (string, error) {
	mp4Path := strings.TrimSuffix(path, filepath.Ext(path)) + ".mp4"

	cmd := exec.Command("ffmpeg", "-y", "-i", path, "-c", "copy", "-movflags", "+faststart", mp4Path)
	time.Sleep(5 * time.Second)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("ffmpeg mov->mp4 failed: %w: %s", err, string(output))
	}
	// Give the filesystem a moment to flush the remuxed file to disk before the
	// upload step reads it.
	return mp4Path, nil
}

// uploadVideo sends the file to the Files API (POST /v1/files) so a later
// request can reference it by id.
func uploadVideo(apiKey, path string) (UploadedFile, error) {

	video, err := os.Open(path)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("reading video: %w", err)
	}
	defer video.Close()

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	// The API recommends sending purpose and expiry before the file.
	fields := [][2]string{
		{"purpose", "user_data"},
		{"expires_after[anchor]", "created_at"},
		{"expires_after[seconds]", uploadExpirySeconds},
	}
	for _, field := range fields {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return UploadedFile{}, err
		}
	}
	// mp4 is the only video format the API accepts.
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition",
		fmt.Sprintf(`form-data; name="file"; filename=%q`, filepath.Base(path)))
	header.Set("Content-Type", "video/mp4")
	part, err := writer.CreatePart(header)
	if err != nil {
		return UploadedFile{}, err
	}
	if _, err := io.Copy(part, video); err != nil {
		return UploadedFile{}, fmt.Errorf("reading video: %w", err)
	}
	if err := writer.Close(); err != nil {
		return UploadedFile{}, err
	}

	req, err := http.NewRequest(http.MethodPost, apiBaseURL+"/files", &form)
	if err != nil {
		return UploadedFile{}, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	log.Println("context type:", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("uploading video: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return UploadedFile{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return UploadedFile{}, fmt.Errorf("upload error (%s): %s", resp.Status, respBody)
	}

	var uploaded UploadedFile
	if err := json.Unmarshal(respBody, &uploaded); err != nil || uploaded.ID == "" {
		return UploadedFile{}, fmt.Errorf("invalid upload response: %s", respBody)
	}
	return uploaded, nil
}
