package specgen_test

import (
	"slices"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec/specgen"
	"gopkg.in/yaml.v3"
)

func TestWindowHelloOpenAPIContract(t *testing.T) {
	data, err := specgen.Build()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `yaml:"operationId"`
			RequestBody struct {
				Required bool `yaml:"required"`
			} `yaml:"requestBody"`
		} `yaml:"paths"`
		Components struct {
			Schemas map[string]struct {
				AdditionalProperties *bool                        `yaml:"additionalProperties"`
				Properties           map[string]openAPISchemaNode `yaml:"properties"`
				Required             []string                     `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	op := doc.Paths["/api/v1/agents/codex/window-hello"]["post"]
	if op.OperationID != "sendCodexWindowHello" || !op.RequestBody.Required {
		t.Fatal("missing synchronous POST contract")
	}
	req := doc.Components.Schemas["CodexWindowHelloRequest"]
	if len(req.Properties) != 1 || req.AdditionalProperties == nil || *req.AdditionalProperties || !slices.Equal(req.Required, []string{"expectedActiveAccountId"}) {
		t.Fatalf("request schema=%+v", req)
	}
	res := doc.Components.Schemas["CodexWindowHelloResponse"]
	if len(res.Properties) != 7 || !slices.Equal(res.Properties["dispatchState"].Enum, []string{"not_dispatched", "may_have_dispatched", "completed"}) || !slices.Equal(res.Required, []string{"accountId", "outcome", "reasonCode", "dispatchState", "finishedAt"}) {
		t.Fatalf("result schema=%+v", res)
	}
	for _, key := range []string{"quotaCheckedAt", "processStartedAt"} {
		if res.Properties[key].Type != "string" || res.Properties[key].Format != "date-time" {
			t.Fatalf("optional time %s allows null or is not a timestamp", key)
		}
	}
}
