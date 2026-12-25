package helps

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// PayloadFinalizer applies user rules to a fully prepared business payload.
// Each rebuilt attempt must start from the unconfigured body, not a previous result.
type PayloadFinalizer func([]byte) []byte

// PayloadRulesReadOriginal reports whether a configured rule compares with the
// payload as the client sent it. Only default rules do.
func PayloadRulesReadOriginal(cfg *config.Config) bool {
	return cfg != nil && (len(cfg.Payload.Default) != 0 || len(cfg.Payload.DefaultRaw) != 0)
}

// NewPayloadFinalizer snapshots matching context before built-in request mutations.
// The original payload is copied only when a rule reads it.
func NewPayloadFinalizer(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) PayloadFinalizer {
	requestedModel := PayloadRequestedModel(opts, req.Model)
	requestPath := PayloadRequestPath(opts)
	headers := opts.Headers.Clone()
	// The closure can live as long as a stream; it must not hold opts.
	fromProtocol := opts.SourceFormat.String()
	var source []byte
	if PayloadRulesReadOriginal(cfg) {
		source = append(source, original...)
	}
	return func(body []byte) []byte {
		return ApplyPayloadConfigWithRequestForExecutor(cfg, executor, model, protocol, fromProtocol, root, body, source, requestedModel, requestPath, headers)
	}
}

type payloadFinalizerKey struct{}

// WithPayloadFinalizer carries the final barrier through shared request builders.
func WithPayloadFinalizer(ctx context.Context, finalize PayloadFinalizer) context.Context {
	return context.WithValue(ctx, payloadFinalizerKey{}, finalize)
}

// FinalizePayload runs immediately before serialization or transport framing.
func FinalizePayload(ctx context.Context, body []byte) []byte {
	if finalize, ok := ctx.Value(payloadFinalizerKey{}).(PayloadFinalizer); ok && finalize != nil {
		return finalize(body)
	}
	return body
}
