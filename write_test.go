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

// answerPeople and answerWhole are what the withdrawal call knows of its two
// people.
var (
	answerPeople = []answerPerson{{"Jolene", "Marbury", "jolene-marbury-4b7c21"}, {"Zoë", "Ångström", "zoe-angstrom-77"}}
	answerWhole  = []string{"ACoAAFakeMemberId9xQ", "7412000000000000001", "urn:li:fsd_invitation:7412000000000000001",
		"https://www.linkedin.com/in/jolene-marbury-4b7c21"}
)

// answerCtx names answerPeople and answerWhole for the writes made with it.
func answerCtx() context.Context {
	return withAnswerKnown(context.Background(), answerPeople, answerWhole...)
}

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
			ctx := answerCtx()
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
		// platform-smore's review of linkedin-go#44: bodies not recognised.
		"json over 64 KiB": {500, strings.NewReader(`{"included":[` + strings.Repeat(`{"headline":"senior nurse at mercy hospital","summary":"i live with my wife marta in oslo"},`, 1000) + `{}]}`), ErrWriteUnknown},
		"json cut short":   {500, strings.NewReader(`{"included":[{"headline":"senior nurse at mercy hospital","summary":"i live`), ErrWriteUnknown},
		"json prefix":      {500, strings.NewReader(`for (;;);{"headline": "senior nurse at mercy hospital"}`), ErrWriteUnknown},
		"html after text":  {500, strings.NewReader(`Error: <html><script>var secret = marta lives here</script></html>`), ErrWriteUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			c := offlineClient(func(req *http.Request) (*http.Response, error) {
				r := response(req, tc.status, "")
				r.Body = io.NopCloser(tc.body)
				return r, nil
			})
			_, _, err := c.makeWriteRequest(answerCtx(), apiBase+"/voyagerMessagingDashMessengerMessages?action=createMessage", []byte(`{}`))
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
		if got := answerWords(in, knownOf([]answerPerson{{first: "Jolene"}})); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := answerWords("Hello JOLENE and jolene, Zoë and zoë", knownOf([]answerPerson{{first: "Jolene"}, {first: "Zoë"}})); got != "_ and _ and _" {
		t.Errorf("known values kept: %q", got)
	}
}

// A failed confirmation dialog withdrew nothing, and still has its answer text.
func TestWithdrawalNotStartedKeepsAnswerText(t *testing.T) {
	failed := withAnswerText(answerCtx(), &WriteError{StatusCode: 500, Cause: ErrWriteUnknown, Answer: &WriteBodyShape{Format: "html", Bytes: 30}}, []byte("<p>Dialog unavailable</p>"))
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

// knownOf is what withAnswerKnown knows of people and whole.
func knownOf(people []answerPerson, whole ...string) *answerKnown {
	known, _ := withAnswerKnown(context.Background(), people, whole...).Value(answerKnownKey{}).(*answerKnown)
	return known
}

// Markup the HTML branch reads: after a byte-order mark, and with > inside a
// quoted attribute. No script, attribute or field off the list gets through.
func TestWriteAnswerTextMarkupEdges(t *testing.T) {
	known := knownOf(answerPeople, answerWhole...)
	for name, tc := range map[string]struct{ body, want string }{
		"byte-order mark":  {"\ufeff<html><script>var secret = marta lives here</script><p>Internal Server Error</p></html>", "Internal Server Error"},
		"quoted attribute": {`<p title="a > senior nurse at mercy">Error</p>`, "Error"},
		"single quotes":    {`<p title='a > senior nurse at mercy'>Error</p>`, "Error"},
		"short answer":     {`<html><body>Internal Server Error</body></html>`, "Internal Server Error"},
	} {
		if got := writeAnswerText([]byte(tc.body), known); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Known values are checked word by word (sec-smore's rule): a word that holds
// one of 4 or more letters goes whole; one of 2 or 3 letters only as a whole
// letter run. A code goes when it holds a long value or is a short one.
func TestWriteAnswerTextDropsWholeWordsWithKnownValues(t *testing.T) {
	al := []answerPerson{{"Al", "Smith", "alsmith"}}
	jan := []answerPerson{{"Jan", "Doe", "jandoemarketing"}}
	for name, tc := range map[string]struct {
		people     []answerPerson
		whole      []string
		body, want string
	}{
		"short name inside a word":    {al, nil, "an invalid value", "an invalid value"},
		"short name as a word":        {al, nil, "no access for al, al's alsmith al here", "no access for _ here"},
		"joined names and public id":  {jan, nil, "to jandoe or doejan or jandoemarketing here", "to _ or _ or _ here"},
		"slug holds the name":         {[]answerPerson{{"Jane", "Doe", "janedoemarketing"}}, nil, "no access to janedoemarketing here", "no access to _ here"},
		"part of a two-part name":     {[]answerPerson{{"Maria Jose", "Garcia Lopez", "maria-garcia"}}, nil, "no access for maria or lopez here", "no access for _ or _ here"},
		"email holding the name":      {[]answerPerson{{"Jolene", "Marbury", "kittenlover"}}, nil, "for kittenlovermarbury@example.test here", "for _ here"},
		"name inside a word":          {[]answerPerson{{"Jolene", "Marbury", "jm"}}, nil, "for privatejolenemail here", "for _ here"},
		"accents from the public id":  {[]answerPerson{{"José", "Núñez", "jose-nunez"}}, nil, "for jose nunez here", "for _ here"},
		"name across a line break":    {[]answerPerson{{"Jolene", "Marbury", "jm"}}, nil, "for jolene\nmarbury\u00a0here", "for _ here"},
		"hyphenated name as one word": {[]answerPerson{{"Li-Na", "Wu", "x9"}}, nil, "no access for lina or linawu or wulina here", "no access for _ or _ or _ here"},
		"apostrophe name as one word": {[]answerPerson{{"Joan", "D'Arc", "x9"}}, nil, "no access for darc or joandarc here", "no access for _ or _ here"},
		"code with a long name":       {al, nil, `{"code":"SMITH_STATE"}`, ""},
		"code kept":                   {al, nil, `{"code":"INVALID_STATE"}`, "code: INVALID_STATE"},
		"code that is a short name":   {al, nil, `{"code":"AL","errorCode":"AL_SMITH"}`, ""},
		"code with a profile address known": {[]answerPerson{{"Jolene", "Marbury", "jolene-marbury-4b7c21"}}, []string{"https://www.linkedin.com/in/jolene-marbury-4b7c21/", "urn:li:fsd_profile:ACoAAFakeMemberId9xQ"},
			`{"exceptionClass":"com.linkedin.restli.server.RestLiServiceException"}`, "exceptionClass: com.linkedin.restli.server.RestLiServiceException"},
	} {
		if got := writeAnswerText([]byte(tc.body), knownOf(tc.people, tc.whole...)); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Elements that hold data, not visible words, and data inside a message or
// visible text, never reach the text.
func TestWriteAnswerTextHiddenElementsAndInnerData(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"code element":     {`<code style="display:none">{"headline": "senior nurse at mercy hospital"}</code><p>Error</p>`, "Error"},
		"template":         {`<template><p>senior nurse at mercy</p></template><p>Error</p>`, "Error"},
		"textarea":         {`<textarea>my wife marta lives here</textarea><p>Error</p>`, "Error"},
		"json in message":  {`{"message":"Request failed: {\"headline\": \"senior nurse at mercy\"}"}`, "message: Request failed: _"},
		"json in html":     {`<p>Request failed: &#123;&quot;headline&quot;: &quot;senior nurse at mercy&quot;&#125;</p>`, "Request failed: _"},
		"markup in html":   {`<p>Error &lt;b&gt;senior nurse&lt;/b&gt;</p>`, "Error _"},
		"brackets in text": {`Request failed: [senior nurse at mercy]`, ""},
		// sec-smore's review of f3b1d159: each element ends at its own tag.
		"style in template":       {`<template><style>p</style><p>senior nurse at mercy</p></template><p>Error</p>`, "Error"},
		"closing tag in a script": {`<script>var tag = "</code>"; var note = "x senior nurse at mercy here"</script><p>Error</p>`, "Error"},
		"script in code":          {`<code><script>x</script> senior nurse at mercy</code><p>Error</p>`, "Error"},
		"nested template":         {`<template><template>x</template><p>senior nurse at mercy</p></template><p>Error</p>`, "Error"},
		"tag cut off in a quote":  {`<p>Error</p><p title="a > senior nurse at mercy`, "Error"},
		"between two code blocks": {`<code>x</code><p>Please try again</p><code>y</code>`, "Please try again"},
		"apostrophe sentence":     {`<p>` + answerSentence + `</p>`, answerSentence},
	} {
		c := offlineClient(func(req *http.Request) (*http.Response, error) { return response(req, 500, tc.body), nil })
		_, _, err := c.makeWriteRequest(answerCtx(), apiBase+"/voyagerMessagingDashMessengerMessages?action=createMessage", []byte(`{}`))
		if got, _ := WriteAnswerText(err); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Only a write that names its people has answer text; every other write is as
// it was before.
func TestWriteAnswerTextOnlyWithKnownValues(t *testing.T) {
	c := offlineClient(func(req *http.Request) (*http.Response, error) {
		return response(req, 500, `{"message":"`+answerSentence+`"}`), nil
	})
	url := apiBase + "/voyagerMessagingDashMessengerMessages?action=createMessage"
	_, _, err := c.makeWriteRequest(context.Background(), url, []byte(`{}`))
	if _, ok := WriteAnswerText(err); ok || !errors.Is(err, ErrWriteUnknown) {
		t.Fatalf("a write without known values has text: %v", err)
	}
	_, _, err = c.makeWriteRequest(answerCtx(), url, []byte(`{}`))
	if text, ok := WriteAnswerText(err); !ok || text != "message: "+answerSentence {
		t.Fatalf("text=%q ok=%t", text, ok)
	}
}
