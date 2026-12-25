package picker

// PreviewUnavailableError means the optional quick preview cannot run.
// A full recommendation can still use the configured ranking model.
type PreviewUnavailableError struct{}

func (*PreviewUnavailableError) Error() string {
	return "Quick preview needs a fast scorer endpoint (EYRIE_PICKER_FAST_SCORER_URL). The full ranking below still works."
}
