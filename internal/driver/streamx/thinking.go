package streamx

// ThinkingDelta (BP-373, magpie 2aea68921b) picks the thinking stream out of
// the vendor field variants: reasoning_content is the common key,
// reasoning_text and reasoning are the alternates a provider may switch to.
// A field name the parser misses loses the whole thinking stream — and the
// zero-output guard reads the turn as an empty reply. Only one of the three
// is ever set on a delta.
func ThinkingDelta(reasoningContent, reasoningText, reasoning string) string {
	if reasoningContent != "" {
		return reasoningContent
	}
	if reasoningText != "" {
		return reasoningText
	}
	return reasoning
}
