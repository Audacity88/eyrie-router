package picker

// PreviewUnavailableError means the optional quick preview cannot run.
// A full recommendation can still use the configured ranking model.
type PreviewUnavailableError struct{}

func (*PreviewUnavailableError) Error() string {
	return "Quick preview needs a configured Jev endpoint (EYRIE_PICKER_JEV_URL) and TFY_API_KEY. The full ranking below still works."
}
