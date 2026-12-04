# MCP Server Module

A reusable Go module (`mcp-server`, package `mcpserver`) that serves the [Model Context Protocol](https://modelcontextprotocol.io/) over HTTP from AWS Lambda, for an application whose users sign in at ESP User.

MCP clients need no registration. A client calls `/v1/mcp`, gets `401` with a `WWW-Authenticate` header naming the server's protected-resource metadata (RFC 9728), reads ESP User's address there, and signs in at ESP User with its metadata document URL as its `client_id` ([metadata-document-clients.md](../../espuser/docs/specs/metadata-document-clients.md)). It then calls the server with an ESP User access token addressed to the server.

| Part | Where |
|---|---|
| Protocol engine, token verification, protected-resource metadata | this module |
| The RainMaker Neo MCP Lambda and its tools | `src/mcp/handlers/mcp_server/` |
| CDK construct (HTTP API, Lambda, routes, role) | `src/mcp/handlers/core.py` |

## Using the module

Add it to the Go workspace:

```
# go.work
use (
    .
    ./src/mcp/mcpserver
)
```

Create a server with an authenticator and the metadata it publishes, register tools, and hand `HandleRequest` to Lambda:

```go
auth := mcpserver.NewOIDCAuthenticator(os.Getenv("USER_ISSUER"), audiences, os.Getenv("USER_JWKS_PARA_NAME"), resolveUser, "smarthome") // scopes every token must carry
server := mcpserver.NewServer("my-mcp-server", "1.0.0", auth, mcpserver.ProtectedResource{
    AuthorizationServer: os.Getenv("USER_ISSUER"),
    Resources:           audiences, // every name the server answers on, each with /v1/mcp
    Scopes:              []string{"openid", "email", "offline_access", "smarthome"},
})
server.RegisterTool(mcpserver.Tool{Name: "my_tool", Description: "Does something useful", InputSchema: mcpserver.InputSchema{Type: "object"}}, handleMyTool)
lambda.Start(server.HandleRequest)
```

| Type or function | What it is |
|---|---|
| `Server`, `NewServer` | The protocol server; `HandleRequest` is the Lambda handler |
| `ProtectedResource` | What the server tells a client before it holds a token: its authorization server, its names and the scopes to ask for |
| `Authenticator`, `NewOIDCAuthenticator` | Verifies an RS256 access token: `iss` is the issuer, `aud` one of the server's names, `token_use` access; no names refuses every token |
| `UserContext`, `UserResolver` | Your project's view of the authenticated user, resolved from the token's `sub` |
| `Tool`, `ToolHandler`, `ToolCallResult` | A tool's definition, handler and result |
| `JSONRPCSuccessResponse`, `JSONRPCErrorResponse`, `ToolErrorResponse` | Response builders |

## What a request gets

| Request | Answer |
|---|---|
| `GET /.well-known/oauth-protected-resource`, or `/.well-known/oauth-protected-resource/v1/mcp` | The RFC 9728 document. `resource` is the server's name on the host the client used, so a client that reached the execute-api URL finds that URL. |
| Any other `GET` | `401` with `WWW-Authenticate: Bearer resource_metadata="https://<host>/.well-known/oauth-protected-resource"` |
| `POST /v1/mcp` without a bearer token | `401`, the same challenge |
| `POST /v1/mcp`: `initialize`, `notifications/initialized` | Answered with any bearer token |
| `POST /v1/mcp`: `tools/list`, `tools/call` | The token must verify, else `401` with `error="invalid_token"`; and carry every required scope, else `403` with `error="insufficient_scope", scope="…"` (RFC 6750 §3.1); a failure to load our own keys is `500`, so the client keeps its token |

## Lambda environment

The construct sets these on the MCP Lambda; `mcp_extra_env` adds more.

| Variable | Meaning |
|---|---|
| `USER_ISSUER` | The ESP User issuer: the authorization server the metadata names, and the `iss` a token must carry |
| `USER_JWKS_PARA_NAME` | The SSM parameter holding the issuer's JWKS |
| `ACCEPTED_AUDIENCES` | The server's own names, comma-separated: its execute-api URL and, when one is mapped, its custom domain's, each with `/v1/mcp` |

## Testing

`go test ./...` in this directory runs the module's specs, which cover token verification and the protected-resource metadata. The RainMaker Neo tools are tested in `src/mcp/handlers/mcp_server/`, and the sign-in end to end in `test/itest/test_metadata_document_clients.py`.
