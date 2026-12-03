package linkedin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

const (
	fixtureAssetURN  = "urn:li:digitalmediaAsset:D4D06AQFixtureAsset"
	fixtureUploadURL = "https://www.linkedin.com/dms-uploads/sp/v2/D4D06AQFixtureAsset/messaging-attachmentFile/B4DZFixture/0?ca=vector_feedshare&cn=uploads&iri=B01-77&sync=0&v=beta&ut=fixture"
)

// uploadMetadataFixture has the shape of the web client's answer to
// voyagerVideoDashMediaUploadMetadata?action=upload for a messaging file:
// the asset URN, a single upload URL on LinkedIn and its headers. The
// identifiers are synthetic; the live check in S'more confirms delivery.
func uploadMetadataFixture(asset, uploadURL string) string {
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"value": map[string]any{
		"$type": "com.linkedin.videocontent.MediaUploadMetadata", "urn": asset, "type": "SINGLE",
		"singleUploadUrl": uploadURL, "singleUploadHeaders": map[string]string{"media-type-family": "DOCUMENT", "Cookie": "stolen"},
		"recipes": []string{"urn:li:digitalmediaRecipe:messaging-attachmentFile"},
	}}})
	return string(body)
}

type attachmentTrace struct {
	mu        sync.Mutex
	endpoints []string
	steps     []string
	register  []map[string]any
	puts      [][]byte
	putHdr    []http.Header
	messages  []map[string]any
}

func (tr *attachmentTrace) add(step string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.steps = append(tr.steps, step)
}

func (tr *attachmentTrace) count(step string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	n := 0
	for _, s := range tr.steps {
		if s == step {
			n++
		}
	}
	return n
}

type attachmentServer struct {
	degree int
	// register answers the nth registration; endpoint is "media" or
	// "video_dash".
	register func(n int) (int, string)
	byPath   func(endpoint string, n int) (int, string)
	put      func(n int) int
	echo     func(message map[string]any) map[string]any
}

// attachmentClient answers reads as fixtureRead does and records each write:
// "register" for the upload registration, "put" for the bytes and "message"
// for createMessage.
func attachmentClient(t *testing.T, tr *attachmentTrace, srv attachmentServer) *Client {
	t.Helper()
	if srv.register == nil {
		srv.register = func(int) (int, string) { return 200, uploadMetadataFixture(fixtureAssetURN, fixtureUploadURL) }
	}
	if srv.put == nil {
		srv.put = func(int) int { return 201 }
	}
	if srv.echo == nil {
		srv.echo = func(message map[string]any) map[string]any {
			v := createMessageValue(message["originToken"].(string), message["body"])
			v["renderContentUnions"] = message["renderContentUnions"]
			return v
		}
	}
	return offlineClient(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet:
			return fixtureRead(req, srv.degree), nil
		case req.Method == http.MethodPost && (req.URL.Path == "/voyager/api/voyagerMediaUploadMetadata" || req.URL.Path == "/voyager/api/voyagerVideoDashMediaUploadMetadata") && req.URL.Query().Get("action") == "upload":
			endpoint := "media"
			if strings.Contains(req.URL.Path, "VideoDash") {
				endpoint = "video_dash"
			}
			if req.GetBody != nil {
				t.Fatal("replayable upload registration")
			}
			var payload map[string]any
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			tr.mu.Lock()
			tr.register = append(tr.register, payload)
			tr.endpoints = append(tr.endpoints, endpoint)
			n := len(tr.register)
			tr.mu.Unlock()
			tr.add("register")
			if srv.byPath != nil {
				status, body := srv.byPath(endpoint, n)
				return response(req, status, body), nil
			}
			status, body := srv.register(n)
			return response(req, status, body), nil
		case req.Method == http.MethodPut && strings.HasPrefix(req.URL.String(), "https://www.linkedin.com/dms-uploads/"):
			if req.GetBody != nil {
				t.Fatal("replayable upload")
			}
			data, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			tr.mu.Lock()
			tr.puts = append(tr.puts, data)
			tr.putHdr = append(tr.putHdr, req.Header.Clone())
			n := len(tr.puts)
			tr.mu.Unlock()
			tr.add("put")
			return response(req, srv.put(n), ""), nil
		case req.Method == http.MethodPost && req.URL.Path == "/voyager/api/voyagerMessagingDashMessengerMessages":
			var payload map[string]any
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			message := payload["message"].(map[string]any)
			tr.mu.Lock()
			tr.messages = append(tr.messages, payload)
			tr.mu.Unlock()
			tr.add("message")
			body, _ := json.Marshal(map[string]any{"value": srv.echo(message)})
			return response(req, 200, string(body)), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
}

func csvFile() MessageFile {
	return MessageFile{Name: "leads – Q4.csv", MediaType: "text/csv", Data: []byte("name,company\nAda,Example\n")}
}

func dmParams(files ...MessageFile) DirectMessageParams {
	return DirectMessageParams{RecipientURN: "urn:li:fsd_profile:RECIPIENT", RecipientProfileURL: "https://www.linkedin.com/in/recipient", ExpectedSenderURN: "urn:li:fsd_profile:SELF", Body: "here is the list", Files: files}
}

func messageFiles(t *testing.T, payload map[string]any) []map[string]any {
	t.Helper()
	unions, _ := payload["message"].(map[string]any)["renderContentUnions"].([]any)
	out := []map[string]any{}
	for _, u := range unions {
		out = append(out, u.(map[string]any)["file"].(map[string]any))
	}
	return out
}

func TestMessageFileUploadThenSend(t *testing.T) {
	t.Run("one-off DM", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1})
		receipt, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile()))
		if err != nil || receipt == nil || receipt.MessageURN != createdMessageURN {
			t.Fatalf("receipt=%+v err=%v", receipt, err)
		}
		if got := strings.Join(tr.steps, ","); got != "register,put,message" {
			t.Fatalf("steps=%s", got)
		}
		reg := tr.register[0]
		if reg["mediaUploadType"] != "MESSAGING_FILE_ATTACHMENT" || reg["filename"] != "leads – Q4.csv" || reg["fileSize"] != float64(len(csvFile().Data)) {
			t.Fatalf("registration=%v", reg)
		}
		if !bytes.Equal(tr.puts[0], csvFile().Data) || tr.putHdr[0].Get("Content-Type") != "text/csv" || tr.putHdr[0].Get("csrf-token") == "" {
			t.Fatalf("upload bytes or headers changed: %q %v", tr.puts[0], tr.putHdr[0])
		}
		if tr.putHdr[0].Get("media-type-family") != "DOCUMENT" || tr.putHdr[0].Get("Cookie") == "stolen" {
			t.Fatalf("upload headers: %v", tr.putHdr[0])
		}
		files := messageFiles(t, tr.messages[0])
		if len(files) != 1 || files[0]["assetUrn"] != fixtureAssetURN || files[0]["name"] != "leads – Q4.csv" || files[0]["mediaType"] != "text/csv" || files[0]["byteSize"] != float64(len(csvFile().Data)) || files[0]["url"] != fixtureUploadURL {
			t.Fatalf("file reference=%v", files)
		}
	})
	t.Run("in-thread reply with three files", func(t *testing.T) {
		tr := &attachmentTrace{}
		assets := []string{"urn:li:digitalmediaAsset:A1", "urn:li:digitalmediaAsset:A2", "urn:li:digitalmediaAsset:A3"}
		c := attachmentClient(t, tr, attachmentServer{degree: 2, register: func(n int) (int, string) {
			return 200, `{"value":` + strings.TrimSuffix(strings.TrimPrefix(uploadMetadataFixture(assets[n-1], fixtureUploadURL), `{"data":{"value":`), `}}`) + `}`
		}})
		op, err := c.OpenOutreach(context.Background(), "urn:li:fsd_profile:SELF")
		if err != nil {
			t.Fatal(err)
		}
		defer op.Close()
		p := threadParams()
		p.Body = "exact reply"
		p.Files = []MessageFile{csvFile(), {Name: "a.pdf", MediaType: "application/pdf", Data: []byte("%PDF-1.4\n")}, {Name: "b.xlsx", MediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Data: []byte("PK\x03\x04")}}
		h, err := op.PrepareConversationMessage(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		if tr.count("register")+tr.count("put")+tr.count("message") != 0 {
			t.Fatal("prepare must not upload")
		}
		receipt, err := h.Send(context.Background())
		if err != nil || receipt.ConversationURN != threadURN {
			t.Fatalf("receipt=%+v err=%v", receipt, err)
		}
		if got := strings.Join(tr.steps, ","); got != "register,put,register,put,register,put,message" {
			t.Fatalf("steps=%s", got)
		}
		files := messageFiles(t, tr.messages[0])
		if len(files) != 3 || files[0]["assetUrn"] != assets[0] || files[2]["assetUrn"] != assets[2] || tr.messages[0]["message"].(map[string]any)["conversationUrn"] != threadURN {
			t.Fatalf("files=%v", files)
		}
	})
	t.Run("text-only sends no file and no upload", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1})
		if _, err := c.SendMessageWithReceipt(context.Background(), dmParams()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(tr.steps, ","); got != "message" || len(messageFiles(t, tr.messages[0])) != 0 {
			t.Fatalf("steps=%s", got)
		}
	})
}

func TestMessageFileRefusedUploadSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		srv      attachmentServer
		steps    string
		status   int
		alsoCode error
	}{
		{"registration refused", attachmentServer{register: func(int) (int, string) {
			return 403, `{"status":403,"code":"FORBIDDEN","message":"fixture refusal"}`
		}}, "register", 403, nil},
		{"registration rate limited", attachmentServer{register: func(int) (int, string) { return 429, `{}` }}, "register", 429, ErrRateLimited},
		{"bytes refused", attachmentServer{put: func(int) int { return 400 }}, "register,put", 400, ErrWriteRejected},
		{"second file's bytes refused", attachmentServer{put: func(n int) int {
			if n == 2 {
				return 500
			}
			return 201
		}}, "register,put,register,put", 500, nil},
		{"registration without an asset", attachmentServer{register: func(int) (int, string) {
			return 200, `{"data":{"value":{"singleUploadUrl":"` + fixtureUploadURL + `"}}}`
		}}, "register", 0, ErrParseFailed},
		{"upload URL off LinkedIn", attachmentServer{register: func(int) (int, string) {
			return 200, uploadMetadataFixture(fixtureAssetURN, "https://uploads.example.com/put")
		}}, "register", 0, ErrParseFailed},
		{"multipart upload", attachmentServer{register: func(int) (int, string) {
			return 200, strings.Replace(uploadMetadataFixture(fixtureAssetURN, fixtureUploadURL), `"SINGLE"`, `"MULTIPART"`, 1)
		}}, "register", 0, ErrParseFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &attachmentTrace{}
			tc.srv.degree = 1
			c := attachmentClient(t, tr, tc.srv)
			files := []MessageFile{csvFile(), csvFile()}
			_, err := c.SendMessageWithReceipt(context.Background(), dmParams(files...))
			if !errors.Is(err, ErrFileUploadFailed) || errors.Is(err, ErrWriteUnknown) || IsWriteUnknown(err) {
				t.Fatalf("err=%v: a failed upload is definite, never unknown", err)
			}
			if tc.alsoCode != nil && !errors.Is(err, tc.alsoCode) {
				t.Fatalf("err=%v want also %v", err, tc.alsoCode)
			}
			var upload *FileUploadError
			if !errors.As(err, &upload) || upload.StatusCode != tc.status {
				t.Fatalf("upload error=%+v", upload)
			}
			if got := strings.Join(tr.steps, ","); got != tc.steps || tr.count("message") != 0 {
				t.Fatalf("steps=%s: no message, and no text-only message instead", got)
			}
		})
	}
}

func TestMessageFileTooLargeOrMalformedMakesNoRequest(t *testing.T) {
	big := MessageFile{Name: "big.csv", MediaType: "text/csv", Data: bytes.Repeat([]byte("a"), MessageFileMaxBytes+1)}
	half := MessageFile{Name: "half.csv", MediaType: "text/csv", Data: bytes.Repeat([]byte("a"), MessageFilesMaxBytes/2+1)}
	for _, tc := range []struct {
		name  string
		files []MessageFile
		want  error
	}{
		{"one file over the cap", []MessageFile{big}, ErrFileTooLarge},
		{"files over the cap together", []MessageFile{half, half}, ErrFileTooLarge},
		{"four files", []MessageFile{csvFile(), csvFile(), csvFile(), csvFile()}, ErrInvalidParams},
		{"empty file", []MessageFile{{Name: "a.csv", MediaType: "text/csv"}}, ErrInvalidParams},
		{"path in the name", []MessageFile{{Name: "../a.csv", MediaType: "text/csv", Data: []byte("a")}}, ErrInvalidParams},
		{"control character in the name", []MessageFile{{Name: "a\r\n.csv", MediaType: "text/csv", Data: []byte("a")}}, ErrInvalidParams},
		{"name too long", []MessageFile{{Name: strings.Repeat("a", 201), MediaType: "text/csv", Data: []byte("a")}}, ErrInvalidParams},
		{"media type with parameters", []MessageFile{{Name: "a.csv", MediaType: "text/csv; charset=utf-8", Data: []byte("a")}}, ErrInvalidParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				requests++
				return fixtureRead(req, 1), nil
			})
			if _, err := c.SendMessageWithReceipt(context.Background(), dmParams(tc.files...)); !errors.Is(err, tc.want) || requests != 0 {
				t.Fatalf("err=%v want=%v requests=%d", err, tc.want, requests)
			}
			op, err := c.OpenOutreach(context.Background(), "urn:li:fsd_profile:SELF")
			if err != nil {
				t.Fatal(err)
			}
			defer op.Close()
			before := requests
			p := threadParams()
			p.Files = tc.files
			if _, err := op.PrepareConversationMessage(context.Background(), p); !errors.Is(err, tc.want) || requests != before {
				t.Fatalf("thread err=%v want=%v requests=%d", err, tc.want, requests-before)
			}
			if _, err := op.PrepareMessage(context.Background(), dmParams(tc.files...)); !errors.Is(err, tc.want) || requests != before {
				t.Fatalf("prepared DM err=%v want=%v requests=%d", err, tc.want, requests-before)
			}
		})
	}
}

func TestMessageFileMissingFromEchoIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		echo func(message map[string]any) map[string]any
	}{
		{"empty render content", func(message map[string]any) map[string]any {
			return createMessageValue(message["originToken"].(string), message["body"])
		}},
		{"no render content at all", func(message map[string]any) map[string]any {
			v := createMessageValue(message["originToken"].(string), message["body"])
			delete(v, "renderContentUnions")
			return v
		}},
		{"another asset", func(message map[string]any) map[string]any {
			v := createMessageValue(message["originToken"].(string), message["body"])
			v["renderContentUnions"] = []any{map[string]any{"file": map[string]any{"assetUrn": "urn:li:digitalmediaAsset:OTHER"}}}
			return v
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &attachmentTrace{}
			c := attachmentClient(t, tr, attachmentServer{degree: 1, echo: tc.echo})
			_, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile()))
			if !IsWriteUnknown(err) || WriteUnknownReason(err) != "attachment_receipt" || errors.Is(err, ErrFileUploadFailed) {
				t.Fatalf("err=%v reason=%q", err, WriteUnknownReason(err))
			}
			if tr.count("message") != 1 {
				t.Fatalf("an unknown send is never repeated: %v", tr.steps)
			}
		})
	}
	t.Run("asset echoed under renderContent", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1, echo: func(message map[string]any) map[string]any {
			v := createMessageValue(message["originToken"].(string), message["body"])
			v["renderContent"] = message["renderContentUnions"]
			return v
		}})
		if _, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile())); err != nil {
			t.Fatal(err)
		}
	})
}

// A 404 or 400 from the messaging media endpoint tries the dash endpoint
// once; any other refusal stops at once. Each failure names its step,
// status, reason, endpoint and LinkedIn's error codes, never its text.
func TestMessageFileRegistrationFallbackAndDiagnostics(t *testing.T) {
	t.Run("404 then the dash endpoint", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1, byPath: func(endpoint string, _ int) (int, string) {
			if endpoint == "media" {
				return 404, `{"status":404}`
			}
			return 200, uploadMetadataFixture(fixtureAssetURN, fixtureUploadURL)
		}})
		if _, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile())); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(tr.endpoints, ","); got != "media,video_dash" || tr.count("message") != 1 {
			t.Fatalf("endpoints %s steps %v", got, tr.steps)
		}
	})
	t.Run("both refused", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1, byPath: func(string, int) (int, string) {
			return 400, `{"status":400,"serviceErrorCode":100,"code":"ILLEGAL_ARGUMENT","message":"secret provider text"}`
		}})
		_, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile()))
		var upload *FileUploadError
		if !errors.As(err, &upload) || upload.Step != "register" || upload.StatusCode != 400 || upload.Reason != "refused" || upload.Endpoint != "video_dash" {
			t.Fatalf("err %+v", upload)
		}
		detail := upload.Detail()
		if !strings.Contains(detail, "step=register status=400 reason=refused endpoint=video_dash") || strings.Contains(detail, "secret") {
			t.Fatalf("detail %q", detail)
		}
		if got := strings.Join(tr.endpoints, ","); got != "media,video_dash" || tr.count("message") != 0 {
			t.Fatalf("endpoints %s", got)
		}
	})
	t.Run("403 stops at once", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1, byPath: func(string, int) (int, string) { return 403, `{"status":403}` }})
		_, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile()))
		var upload *FileUploadError
		if !errors.As(err, &upload) || upload.Reason != "refused" || upload.Endpoint != "media" || len(tr.endpoints) != 1 {
			t.Fatalf("err %+v endpoints %v", upload, tr.endpoints)
		}
	})
	t.Run("upload host and reason on a refused PUT", func(t *testing.T) {
		tr := &attachmentTrace{}
		c := attachmentClient(t, tr, attachmentServer{degree: 1, put: func(int) int { return 415 }})
		_, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile()))
		var upload *FileUploadError
		if !errors.As(err, &upload) || upload.Step != "upload" || upload.StatusCode != 415 || upload.Reason != "refused" || upload.UploadHost != "www.linkedin.com" || upload.Endpoint != "media" {
			t.Fatalf("err %+v", upload)
		}
		if strings.Contains(upload.Detail(), "dms-uploads") || strings.Contains(upload.Detail(), "ut=") {
			t.Fatalf("detail leaks the upload path: %q", upload.Detail())
		}
	})
	t.Run("bad registration answers name their reason", func(t *testing.T) {
		for want, body := range map[string]string{
			"bad_response": `{"data":{}}`,
			"no_asset":     `{"data":{"value":{"singleUploadUrl":"` + fixtureUploadURL + `"}}}`,
			"upload_url":   uploadMetadataFixture(fixtureAssetURN, "https://uploads.example.com/put"),
			"multipart":    strings.Replace(uploadMetadataFixture(fixtureAssetURN, fixtureUploadURL), `"SINGLE"`, `"MULTIPART"`, 1),
		} {
			tr := &attachmentTrace{}
			c := attachmentClient(t, tr, attachmentServer{degree: 1, register: func(int) (int, string) { return 200, body }})
			_, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile()))
			var upload *FileUploadError
			if !errors.As(err, &upload) || upload.Reason != want {
				t.Fatalf("%s: %+v", want, upload)
			}
		}
	})
	t.Run("an answer that references an included entity", func(t *testing.T) {
		tr := &attachmentTrace{}
		body := `{"data":{"*value":"urn:li:fsd_mediaUpload:1"},"included":[{"entityUrn":"urn:li:fsd_mediaUpload:1","urn":"` + fixtureAssetURN + `","type":"SINGLE","singleUploadUrl":"` + fixtureUploadURL + `"}]}`
		c := attachmentClient(t, tr, attachmentServer{degree: 1, register: func(int) (int, string) { return 200, body }})
		if _, err := c.SendMessageWithReceipt(context.Background(), dmParams(csvFile())); err != nil {
			t.Fatal(err)
		}
	})
}
