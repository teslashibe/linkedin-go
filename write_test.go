package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

// Made-up people and secrets an answer could repeat (smore-agents#1921). None
// belongs to anyone.
var answerPlanted = []string{
	"Jolene Marbury", "jolene marbury", "Zoë Ångström",
	"https://www.linkedin.com/in/jolene-marbury-4b7c21", "ACoAAFakeMemberId9xQ", "7412000000000000001",
	"jolene.marbury@fake-mail.test", "li_at=AQEDAFakeCookieValueZZ", "ajax:5550001112223334445", "FakeTokenQwertyuiop123456",
}

// answerKnown is what the withdrawal call knows of its two people.
var answerKnown = []string{"Jolene Marbury", "Jolene", "Marbury", "Zoë Ångström", "Zoë", "Ångström", "jolene-marbury-4b7c21",
	"ACoAAFakeMemberId9xQ", "7412000000000000001", "jolene.marbury@fake-mail.test"}

const answerSentence = "This request can't be completed, please try again later."

// answerLeaks names each planted value, or any 6-character piece of one, that
// text holds, ignoring case. A profile address is checked from its member's
// part on: LinkedIn's own host is public and an allowed word.
func answerLeaks(text string) []string {
	lower := strings.ToLower(text)
	leaks := []string{}
	for _, value := range answerPlanted {
		runes := []rune(strings.ToLower(strings.TrimPrefix(value, "https://www.linkedin.com")))
		for i := 0; i+6 <= len(runes); i++ {
			if piece := string(runes[i : i+6]); strings.Contains(lower, piece) {
				leaks = append(leaks, value+" ("+piece+")")
				break
			}
		}
	}
	return leaks
}

// across puts value so it starts a few bytes before byte 512 of the result,
// after small-letter words that are kept.
func across(value string) string {
	return strings.Repeat("word ", 101) + value + " end"
}

// Every kind of answer gives LinkedIn's words, codes and plain sentences, and
// none of the people, cookies or tokens in it, whole or in part.
func TestWriteAnswerTextKeepsOnlyHarmlessWords(t *testing.T) {
	plant := strings.Join(answerPlanted, " ")
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"json": {
			body: `{"status":500,"serviceErrorCode":100,"code":"INTERNAL_SERVER_ERROR","exceptionClass":"com.linkedin.restli.server.RestLiServiceException",` +
				`"message":"` + answerSentence + ` ` + strings.ReplaceAll(plant, `"`, ``) + `","firstName":"Jolene","data":{"publicIdentifier":"jolene-marbury-4b7c21","errorCode":"Jolene","errors":[{"message":"jolene marbury invitation 7412000000000000001 not found"}]},` +
				`"status2":"` + "ACoAAFakeMemberId9xQ" + `","code3":1234567}`,
			want: []string{"status: 500", "serviceErrorCode: 100", "code: INTERNAL_SERVER_ERROR", "exceptionClass: com.linkedin.restli.server.RestLiServiceException", "message: " + answerSentence, "message: _ invitation _ not found"},
		},
		"rsc": {
			body: "0:{\"props\":{\"name\":\"Jolene Marbury\"}}\n1:E{\"digest\":\"FakeTokenQwertyuiop123456\",\"message\":\"" + answerSentence + " " + plant + "\"}\n2:[\"$\",\"div\",null,{\"children\":\"" + plant + "\"}]\n",
			want: []string{"message: " + answerSentence + " _"},
		},
		"html": {
			body: `<!DOCTYPE html><html><head><title>Error</title><style>.x{}</style></head><body data-member="ACoAAFakeMemberId9xQ"><p class="msg">` + answerSentence + `</p><a href="https://www.linkedin.com/in/jolene-marbury-4b7c21">` + plant + `</a></body></html>`,
			want: []string{"Error " + answerSentence + " _"},
		},
		"plain": {
			body: answerSentence + " " + plant,
			want: []string{answerSentence + " _"},
		},
		"sign-in page": {
			body: `<html><head><title>LinkedIn Login, Sign in</title><script>window.csrf="ajax:5550001112223334445";var t="FakeTokenQwertyuiop123456";</script></head>` +
				`<body><form><input type="hidden" name="loginCsrfParam" value="FakeTokenQwertyuiop123456"><input name="session_key" value="jolene.marbury@fake-mail.test"></form>` +
				`<p>Welcome back, Jolene Marbury. ` + answerSentence + `</p><!-- li_at=AQEDAFakeCookieValueZZ --></body></html>`,
			want: []string{"LinkedIn _ Sign in", "_ back, _ " + answerSentence},
		},
		"across the limit": {
			body: across("Jolene Marbury"),
			want: []string{"word word"},
		},
		"small name across the limit": {
			body: across("jolene.marbury@fake-mail.test") + " " + across("jolene") + " " + across("ACoAAFakeMemberId9xQ"),
			want: []string{"word word"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				r := response(req, 500, tc.body)
				r.Header.Set("Set-Cookie", "li_at=AQEDAFakeCookieValueZZ")
				return r, nil
			})
			ctx := withAnswerKnown(context.Background(), answerKnown...)
			_, _, err := c.makeWriteRequest(ctx, apiBase+"/voyagerMessagingDashMessengerMessages?action=createMessage", []byte(`{}`))
			var stated *WriteError
			if !errors.Is(err, ErrWriteUnknown) || !errors.As(err, &stated) || stated.StatusCode != 500 {
				t.Fatalf("err=%v", err)
			}
			if shape, ok := WriteBodyShapeOf(err); !ok || shape.Bytes != len(tc.body) {
				t.Fatalf("shape=%+v ok=%t", shape, ok)
			}
			text, ok := WriteAnswerText(err)
			if !ok || len(text) > WriteAnswerTextLimit || !utf8.ValidString(text) {
				t.Fatalf("text=%q ok=%t (%d bytes)", text, ok, len(text))
			}
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("text %q lacks %q", text, want)
				}
			}
			if leaks := answerLeaks(text + " " + err.Error()); len(leaks) > 0 {
				t.Fatalf("leaked %v in %q / %q", leaks, text, err.Error())
			}
		})
	}
}

// No answer, an answer with nothing harmless in it, a success and a body that
// broke off give no text, and the error is as it was.
func TestWriteAnswerTextAbsent(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   io.Reader
		cause  error
	}{
		"empty":       {500, strings.NewReader(""), ErrWriteUnknown},
		"markup only": {503, strings.NewReader(`<html><head><style>p{}</style></head></html>`), ErrWriteUnknown},
		"ids only":    {500, strings.NewReader(`{"data":{"entityUrn":"urn:li:fsd_profile:ACoAAFakeMemberId9xQ","name":"Jolene Marbury"}}`), ErrWriteUnknown},
		"broken body": {502, io.MultiReader(strings.NewReader("<h1>Bad gateway</h1>"), failingBody{}), ErrWriteUnknown},
		"success":     {200, strings.NewReader(`{}`), nil},
	} {
		t.Run(name, func(t *testing.T) {
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				r := response(req, tc.status, "")
				r.Body = io.NopCloser(tc.body)
				return r, nil
			})
			_, _, err := c.makeWriteRequest(context.Background(), apiBase+"/voyagerMessagingDashMessengerMessages?action=createMessage", []byte(`{}`))
			if tc.cause == nil && err != nil || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("err=%v", err)
			}
			if text, ok := WriteAnswerText(err); ok || text != "" {
				t.Fatalf("text=%q", text)
			}
		})
	}
}

// Words: small letters with one inner or final mark, or a fixed capitalised
// word; anything else, numbers included, is "_", one per run.
func TestWriteAnswerWords(t *testing.T) {
	for in, want := range map[string]string{
		answerSentence:                          answerSentence,
		"Please retry: the server isn't ready!": "Please retry: the server isn't ready!",
		"Error 500 at 12:04 for Jolene":         "Error _ at _ for _",
		"a..b x'y'z abcdefghijklmnopqrstu ok":   "_ ok",
		"abcdefghijklmnopqrst.":                 "abcdefghijklmnopqrst.",
		"jolene MARBURY zoë":                    "_",
		"":                                      "",
	} {
		if got := answerWords(in, []string{"Jolene"}); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := answerWords("Hello JOLENE and jolene, Zoë and zoë", []string{"Jolene", "Zoë"}); got != "_ and _ and _" {
		t.Errorf("known values kept: %q", got)
	}
}

// A failed confirmation dialog withdrew nothing, and still has its answer text.
func TestWithdrawalNotStartedKeepsAnswerText(t *testing.T) {
	failed := withAnswerText(context.Background(), &WriteError{StatusCode: 500, Cause: ErrWriteUnknown, Answer: &WriteBodyShape{Format: "html", Bytes: 30}}, []byte("<p>Dialog unavailable</p>"))
	err := withdrawalNotStarted(failed)
	var stated *WriteError
	if !errors.Is(err, ErrWithdrawalNotStarted) || errors.Is(err, ErrWriteUnknown) || !errors.As(err, &stated) || stated.StatusCode != 500 || stated.Answer == nil {
		t.Fatalf("err=%v", err)
	}
	if text, ok := WriteAnswerText(err); !ok || text != "_ unavailable" {
		t.Fatalf("text=%q ok=%t", text, ok)
	}
	if _, ok := WriteAnswerText(withdrawalNotStarted(context.DeadlineExceeded)); ok {
		t.Fatal("a cut with no answer has text")
	}
}
