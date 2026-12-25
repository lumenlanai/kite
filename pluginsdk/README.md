# Plugin SDK

## Proxy delivery: requests sent by the host

A plugin whose connection method uses `"delivery": {"mode": "proxy"}` (protocol
1.2) never receives the account token. It hands each request to its host, which
checks it, adds the token and sends it:

```go
client := &http.Client{
	Transport: server.Transport(ctx), // ctx of the current tool call
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
```

The host applies these rules:

- `https` on port 443, and only the hosts the method declares.
- No `Authorization`, no header named by the method, no `Host`, `Cookie`,
  `Proxy-*`, hop-by-hop header or `Accept-Encoding`.
- Redirects are returned as they are. Fetch a signed download address yourself,
  without the token.
- A request body of up to 1 MiB, a decoded response of up to 4 MiB, 8 requests
  at a time and 200 per call, all ending with the call.
- `Set-Cookie` and `WWW-Authenticate` are removed, and an echoed token is
  overwritten with asterisks.

A refused request returns a `*server.FetchError` with one of
`fetch_ticket_invalid`, `fetch_host_denied`, `fetch_request_invalid`,
`fetch_encoding_unsupported`, `fetch_too_large`, `fetch_busy`, `fetch_timeout`
or `fetch_failed`.

### What this covers

The host does not give the token to the plugin. It does **not** stop plugin code
from mixing up the tickets of calls in flight, from using the token's
permissions for something else during a call, or from reading the token out of a
response that echoes it in a form the host does not recognise. Local processes of
the same user are not isolated from each other.

### Developing

`devhost.Serve` reads the token from `KITE_DEVHOST_TOKEN`. Your plugin runs in
the same process there, so use a test account. `contract.Run` never reaches the
network: set `Options.Upstream` to a fake service.

## What a confirmation card is about

A tool without a `previewTool` can name, in protocol 1.3, where to read the
words for what a call is about, so that the card shows them instead of an
identifier:

```json
"remove_criterion": {
  "subject": { "tool": "get_milestone", "path": "closeCriteria[code={code}].text" }
}
```

- `tool` is a `read` tool of the same plugin that is not internal. It receives
  the arguments of the call whose names both input schemas declare; when one it
  requires is missing, nothing is read.
- `path` leads into its `structuredContent`. Fields are joined by `.`, and
  `field[key={argument}]` picks the first element of a list whose `key` equals
  that argument of the call, which the input schema of this tool must declare.
  There is no other syntax.
- The card shows at most 200 characters on one line. It is read once, when the
  card opens, within 10 seconds.
- The card lists the readable arguments after the subject, or on their own when
  there is none or it cannot be read. An argument whose value is the subject's
  text is not repeated.
- Changing a subject counts as widening what an upgrade may do.

A subject cannot be combined with `previewTool`.

### Argument names

An input schema `title` can only be written in one language. In protocol 1.3, a
tool that brings its own `inputSchema` (one reached through `forwards`) can name
its arguments in both:

```json
"reject_proposal": {
  "server": "main",
  "upstream": "vendor_reject_proposal",
  "label": { "zh": "驳回提议", "en": "Reject a proposal" },
  "risk": "write",
  "confirmWrite": true,
  "inputSchema": {
    "type": "object",
    "properties": {
      "proposalId": { "type": "string" },
      "rationale": { "type": "string", "title": "Reason" }
    },
    "required": ["proposalId", "rationale"]
  },
  "subject": { "tool": "list_proposals", "path": "items[id={proposalId}].title" },
  "argumentNames": {
    "rationale": { "zh": "理由", "en": "Reason" }
  }
}
```

- Each key is a top-level property of that tool's own `inputSchema`. `zh` and
  `en` are both required, at most 40 characters each.
- A card takes a name from `argumentNames` in its language, else the property's
  `title`, else the first sentence of its `description`.
- Names change only what the card calls an argument. Identifiers, versions and
  secrets stay off the card even when named.
- Renaming shows in an upgrade's changes and does not count as widening.
