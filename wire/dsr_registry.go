package wire

// Metadata only: registering a wire type does not authorize or route it.
// Later lanes add frames in their own file; no shared switch edits are required.
func DSRFrames() map[Type]any {
	out := map[Type]any{}
	for _, lane := range []func() map[Type]any{dsrTAFrames, dsrPHFrames, dsrATFrames, dsrDFFrames, dsrRDFrames, dsrDCFrames, dsrUIFrames, dsrRMFrames, dsrWTFrames} {
		for name, payload := range lane() {
			if _, exists := out[name]; exists {
				panic("duplicate DSR frame: " + string(name))
			}
			out[name] = payload
		}
	}
	return out
}
func DSRErrorCodes() []string {
	out := []string{}
	for _, lane := range []func() []string{dsrTAErrors, dsrPHErrors, dsrATErrors, dsrDFErrors, dsrRDErrors, dsrDCErrors, dsrUIErrors, dsrRMErrors, dsrWTErrors} {
		out = append(out, lane()...)
	}
	return out
}
