# linkedin-go

A Go client for LinkedIn member, network, feed and analytics workflows.

```go
import "github.com/teslashibe/linkedin-go"
```

## Install

```bash
go get github.com/teslashibe/linkedin-go
```

## Auth

LinkedIn session credentials obtained from your browser dev tools:

| Env var | Cookie / header | Where to find |
|---|---|---|
| `LI_AT` | `li_at` cookie | DevTools > Application > Cookies |
| `CSRF_TOKEN` | `JSESSIONID` cookie (strip quotes) | DevTools > Application > Cookies |
| `JSESSIONID` | `JSESSIONID` cookie (with quotes) | DevTools > Application > Cookies |

## Quick start

```go
client := linkedin.New(linkedin.Auth{
    LiAt: os.Getenv("LI_AT"),
    CSRF: os.Getenv("CSRF_TOKEN"),
})

// Search with full UI-parity filters
profiles, err := client.SearchPeople(ctx, linkedin.SearchParams{
    Keywords: "engineering manager",
    GeoURN:   []string{"103644278"}, // US
    Network:  []linkedin.Network{linkedin.NetworkSecond},
})

// Full profile scrape
profile, err := client.GetProfile(ctx, "satyanadella")
fmt.Println(profile.FullName(), profile.Headline)

// Recent posts + comments authored by the member
posts, err := client.GetUserPosts(ctx, linkedin.UserPostParams{Member: "satyanadella", Count: 10})
comments, err := client.GetUserComments(ctx, linkedin.UserCommentParams{Member: "satyanadella", Count: 10})
```

## Host-owned outreach

`GetMe` establishes the authenticated member's immutable `fsd_profile` identity.
`ResolveMember` checks an exact profile URL and the sender's observed relationship;
`ResolveCommentTarget` binds a post and optional parent comment to one thread.
Approved writes use `SendMessageWithReceipt`, `CreateComment`, and
`SendConnectionInvitation`. They require the expected sender identity and return
provider creation identifiers. The new methods remain private to the host's
application policy rather than adding raw provider MCP tools.

Every POST gets one attempt, including existing write methods. Reads retain their
configured retries. `ErrWriteUnknown` means dispatch occurred without a trustworthy
acknowledgement; the host must preserve that outcome and must not replay it.
The host owns approval, cadence, scheduling, tenant boundaries, session encryption,
and reconnecting the same immutable account.

Use `WithBrowserProfile` with `BrowserProfileFromUserAgent` for a captured desktop
Chrome UA. The derived profile leaves timezone and display unknown; the client
omits `x-li-track` until those values are supplied. After strict self verification,
`VerifiedMemberURN` and `AuthSnapshot` let the host fence and encrypt legitimate
cookie rotations.

### Files on a message

`DirectMessageParams.Files` and `ConversationMessageParams.Files` take up to
`MessageFileLimit` (3) files, each a name, a bare MIME type and the bytes, up to
`MessageFileMaxBytes` (10 MB) each and `MessageFilesMaxBytes` (10 MB) together.
These are this SDK's caps, not LinkedIn's, which are unverified. The SDK checks
count, size and name (no path separators or control characters, up to 200
characters) before any request; the host decides which file types it allows.

Send uploads each file as the web client does, then sends the text and the file
references in one `createMessage`:

1. `POST voyagerMediaUploadMetadata?action=upload` (and, only if that answers 400
   or 404, `voyagerVideoDashMediaUploadMetadata?action=upload`) with
   `mediaUploadType: MESSAGING_FILE_ATTACHMENT`, the file name and size. The answer
   must name a `urn:li:digitalmediaAsset:` and a single HTTPS upload URL on a
   `linkedin.com` host; anything else is refused before the bytes go anywhere.
2. `PUT` the bytes to that URL once, never replayed.
3. `createMessage` with one `renderContentUnions` `file` entry per asset.

Errors:

- `ErrFileTooLarge` or `ErrInvalidParams`: refused before any request.
- `ErrFileUploadFailed` (a `*FileUploadError` with the step, HTTP status, a bounded
  `Reason` from `FileUploadReasons`, the registration `Endpoint`, the `UploadHost`
  and LinkedIn's error codes in `Observation`; `Detail()` is one log-safe line): an
  upload was refused or failed, so no message was sent. It is definite, never
  `ErrWriteUnknown`, and the SDK never falls back to sending the text alone. A
  rate limit or expired session also unwraps to `ErrRateLimited` or `ErrUnauthorized`.
- `ErrWriteUnknown` with `WriteUnknownReason(err) == "attachment_receipt"`: the
  message was sent but LinkedIn's answer does not name every uploaded asset, so
  the text may have gone without a file. Treat it like any unknown write: don't repeat.

The upload request shapes follow LinkedIn's web client; the tests use synthetic
answers of that shape, and a host's live send is the delivery check.

See [the contract and pinned protocol evidence](docs/outreach.md) for caps,
receipt fidelity, unsupported actions, and outstanding live delivery gates.

## Search filters

All filters available in the LinkedIn UI are supported:

| Field | Type | Description |
|---|---|---|
| `Keywords` | `string` | Search query |
| `Network` | `[]Network` | `F` (1st), `S` (2nd), `O` (3rd+) |
| `CurrentCompany` | `[]string` | Company URNs |
| `PastCompany` | `[]string` | Company URNs |
| `GeoURN` | `[]string` | Location URNs |
| `Industry` | `[]string` | Industry codes |
| `School` | `[]string` | School URNs |
| `Title` | `string` | Job title filter |
| `ProfileLanguage` | `[]string` | `"en"`, `"fr"`, etc. |
| `ConnectionOf` | `string` | Profile URN (friend-of-friend) |
| `Spotlight` | `[]Spotlight` | `OPEN_TO_WORK`, `HIRING` |
| `Start` | `int` | Pagination offset |
| `Count` | `int` | Results per page (default 10, max 49) |

## Human-readable resolvers

Don't know the URN for a location, company, or school? Resolve it:

```go
geos, _ := client.ResolveLocations(ctx, "San Francisco")
// [{URN: "urn:li:fsd_geo:102277331", Name: "San Francisco, California, US"}, ...]

companies, _ := client.ResolveCompanies(ctx, "Google")
schools, _ := client.ResolveSchools(ctx, "Stanford")
```

## Options

```go
client := linkedin.New(auth,
    linkedin.WithRetry(5, time.Second),             // 5 attempts, 1s base backoff
    linkedin.WithQueryIDs("newSearchID", ""),        // override Voyager query IDs
    linkedin.WithUserAgent("custom-agent/1.0"),
    linkedin.WithProxyURL("http://user:pass@host:port"), // sticky egress per client
    linkedin.WithHTTPClient(&http.Client{Timeout: 60*time.Second}),
)

// Disable retry entirely
client := linkedin.New(auth, linkedin.WithRetry(0, 0))
```

## Multi-account pool (sticky proxy per account)

Rotate N burner sessions without sharing one IP. Each `Account` owns its own
cookies, daily budget, fingerprint, and sticky proxy. Acquire a `Lease` for the
full multi-call unit of work (profile + posts + comments) so affinity stays on
one identity + IP.

When the pool has more than one account, `ProxyURL` is required on every member.

```go
pool, err := linkedin.NewPool([]linkedin.Account{
    {
        ID: "burner-1",
        Auth: linkedin.Auth{LiAt: os.Getenv("LI_AT_1"), CSRF: os.Getenv("LI_CSRF_1")},
        ProxyURL: os.Getenv("LI_PROXY_1"), // sticky residential/mobile
    },
    {
        ID: "burner-2",
        Auth: linkedin.Auth{LiAt: os.Getenv("LI_AT_2"), CSRF: os.Getenv("LI_CSRF_2")},
        ProxyURL: os.Getenv("LI_PROXY_2"),
    },
})
if err != nil {
    log.Fatal(err)
}

lease, err := pool.Acquire(ctx)
if err != nil {
    // ErrNoAccountAvailable — all budgets/cooldowns exhausted
    return err
}
defer lease.Release()

profile, err := lease.Client.GetProfile(ctx, "satyanadella")
if err != nil {
    lease.ReportError(err) // parks budget/challenge/restricted accounts
    return err
}
```

Round-robin skips members that are in use, over daily budget, in cooldown, or
soft-skipped after auth/challenge errors. `pool.Status()` / `pool.Available()`
are for operator dashboards.

## Response diagnostics

`Client.LastResponse()` returns bounded metadata for the most recently received
HTTP response, including successful responses. `WriteError.Observation` keeps
the exact dispatched response attached to a failed write. It remains available
even if the response body was incomplete and delivery is unknown.

`ResponseObservation` records header presence and validity separately, the
observed and server times, each supported quota family, the effective retry
deadline and its source. `Retry-After` and `RateLimit-Reset` numeric values are
delay-seconds. Legacy `X-RateLimit-Reset` and `X-Rate-Limit-Reset` retain both
bounded relative delays and epoch-sized Unix timestamps; `Format` records the
interpretation. Absolute deadlines account for a valid server `Date`. The latest
applicable provider deadline wins. A reset on a successful response creates a
hold only with explicit zero remaining. A 429 without usable timing gets a
labelled one-minute fallback, which is not a claimed provider reset time.

`ParseResponseObservation` exposes the same parser to host transports, and
`Sanitized` validates metadata again before persistence. Neither retains raw
headers, response bodies, URLs, cookies or credentials. Recognized rejection
reasons, bounded numeric service codes and validated request identifiers are
available for diagnostics. A complete 429 with a recognized note restriction
matches both `ErrRateLimited` and `ErrNoteUnavailable`. An incomplete write
response stays `ErrWriteUnknown` and is never automatically replayed.

## MCP support

This package ships an [MCP](https://modelcontextprotocol.io/) tool surface in `./mcp` for use with [`teslashibe/mcptool`](https://github.com/teslashibe/mcptool)-compatible hosts (e.g. [`teslashibe/agent-setup`](https://github.com/teslashibe/agent-setup)). 19 tools cover the full client API: people search, profile fetch, group search/fetch/posts/members/membership/post, messaging (list/read/send), and typeahead resolvers (locations, companies, schools).

```go
import (
    "github.com/teslashibe/mcptool"
    linkedin "github.com/teslashibe/linkedin-go"
    linkmcp "github.com/teslashibe/linkedin-go/mcp"
)

client := linkedin.New(linkedin.Auth{...})
provider := linkmcp.Provider{}
for _, tool := range provider.Tools() {
    // register tool with your MCP server, passing client as the
    // opaque client argument when invoking
}
```

A coverage test in `mcp/mcp_test.go` fails if a new exported method is added to `*Client` without either being wrapped by an MCP tool or being added to `mcp.Excluded` with a reason — keeping the MCP surface in lockstep with the package API is enforced by CI rather than convention.

## License

MIT

### Rate-limit diagnostics

A received HTTP 429 carries bounded `ResponseObservation.Diagnostics`: version,
response format, observed body byte count and truncation, parser outcome, code
field types, a fixed endpoint category, and request duration. The SDK retains
known provider reasons, numeric service codes and validated request IDs alongside
these fields. Unknown strings, URLs, cookies, request text and response bodies
are not retained. A generic rate limit does not establish a weekly invitation or
personalized-note quota. Diagnostic parsing does not change dispatch, retry,
cooldown or uncertain-write handling.

## Member reports and connections

Call GetMe to verify the session, then pass the canonical member URN
to MemberAnalytics, RecentProfileViewers or ReadMemberNetwork. Hosts must
authorize aggregate reports, visible viewers and network reads separately.
These methods are excluded from the generic MCP server.

MemberAnalytics accepts overview, content, audience, top_posts,
profile_views and search_appearances. Content, audience and top_posts
accept inclusive UTC dates within the last 365 days. The default is seven
days. Read the interval field for day or week buckets on viewer charts. Reported
totals can differ from the sum of the points. RecentProfileViewers returns
only visibly identified people on the initial page.

ReadMemberNetwork with degree 1 reads up to 49 connections in descending
connection order. Resume with NextStart and deduplicate by MemberURN.
Revisit the head before finishing because pages move. Missing entries alone
do not prove a removal. Degree 2 and ConnectionOf filters use ranked search
pages of ten. The search total is capped. A nil NextStart ends that traversal.
