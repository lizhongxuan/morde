package app

import (
	"context"
	"encoding/json"
	"net/http"
)

type MCPConnectorToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type MCPConnectorToolResult struct {
	IsError            bool
	UnsupportedContent bool
	StructuredContent  json.RawMessage
	Text               []string
	Images             []ModelImage
	Resources          []MCPConnectorToolResource
}

// MCPConnectorToolResource is an already embedded resource returned by an
// approved tool call. A resource link is never followed by the connector.
type MCPConnectorToolResource struct {
	URI       string
	MediaType string
	Text      string
	Blob      []byte
	IsBlob    bool
}

// MCPConnectorToolClient is the app port for the server-side Streamable HTTP adapter.
type MCPConnectorToolClient interface {
	ListTools(context.Context, string, http.Header) ([]MCPConnectorToolDefinition, error)
	CallTool(context.Context, string, http.Header, string, json.RawMessage) (MCPConnectorToolResult, error)
}

type MCPConnectorCredentialProvider interface {
	CredentialHeaders(context.Context, MCPConnectorRecord) (http.Header, error)
}
