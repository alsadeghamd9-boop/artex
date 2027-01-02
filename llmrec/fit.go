package llmrec

import "github.com/Autumn-27/norma/llm"

// ProviderWrapper lets a provider-fitting layer (llmpool) wrap the recorder's
// inner provider for every call, using the wire format and context window set
// through WithFormat and WithContextWindowK. It is a hook instead of a direct
// import so llmrec does not depend on llmpool.
type ProviderWrapper func(inner llm.Provider, format llm.Format, contextWindowK int) llm.Provider

// WrapProvider is installed by llmpool at init time. Nil keeps the recorder a
// pure pass-through to its inner provider.
var WrapProvider ProviderWrapper

func (r *Recorder) fitProvider() llm.Provider {
	if WrapProvider == nil || r.inner == nil {
		return r.inner
	}
	return WrapProvider(r.inner, r.format, r.contextWindowK)
}
