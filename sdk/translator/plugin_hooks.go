package translator

import "context"

// PluginHooks defines optional translator extension hooks provided by plugins.
type PluginHooks interface {
	NormalizeRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) []byte
	TranslateRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) ([]byte, bool)
	NormalizeResponseBefore(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) []byte
	TranslateResponse(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) ([]byte, bool)
	NormalizeResponseAfter(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) []byte
}

// OptionalPluginHooks may be implemented by PluginHooks to report which hooks
// an active plugin currently provides. A hook without a provider is not called,
// which avoids copying complete request bodies and stream events for nothing.
type OptionalPluginHooks interface {
	HasRequestNormalizer() bool
	HasRequestTranslator() bool
	HasResponseNormalizerBefore() bool
	HasResponseTranslator() bool
	HasResponseNormalizerAfter() bool
}

func hasHook(hooks PluginHooks, provided func(OptionalPluginHooks) bool) bool {
	if hooks == nil {
		return false
	}
	optional, ok := hooks.(OptionalPluginHooks)
	return !ok || provided(optional)
}

func hasRequestNormalizer(hooks PluginHooks) bool {
	return hasHook(hooks, OptionalPluginHooks.HasRequestNormalizer)
}

func hasRequestTranslator(hooks PluginHooks) bool {
	return hasHook(hooks, OptionalPluginHooks.HasRequestTranslator)
}

func hasResponseNormalizerBefore(hooks PluginHooks) bool {
	return hasHook(hooks, OptionalPluginHooks.HasResponseNormalizerBefore)
}

func hasResponseTranslator(hooks PluginHooks) bool {
	return hasHook(hooks, OptionalPluginHooks.HasResponseTranslator)
}

func hasResponseNormalizerAfter(hooks PluginHooks) bool {
	return hasHook(hooks, OptionalPluginHooks.HasResponseNormalizerAfter)
}
