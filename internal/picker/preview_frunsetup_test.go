package picker

import (
	"context"
	"errors"
	"testing"
)

func TestFRUNSetupPreviewUnavailable(t *testing.T) {
	want := "Quick preview needs a configured Jev endpoint (EYRIE_PICKER_JEV_URL) and TFY_API_KEY. The full ranking below still works."
	e := &Engine{}
	for _, path := range []string{"direct", "live", "without-live-source"} {
		t.Run(path, func(t *testing.T) {
			var err error
			switch path {
			case "direct":
				_, err = e.Preview(context.Background(), Request{Task: "Fix a Go panic"})
			case "live":
				_, err = e.RecommendWithLive(context.Background(), Request{Task: "Fix a Go panic"}, func(context.Context, *LiveCatalog) error {
					t.Fatal("unavailable preview must not load live observations")
					return nil
				}, true)
			case "without-live-source":
				_, err = e.RecommendWithLive(context.Background(), Request{Task: "Fix a Go panic"}, nil, true)
			}
			var unavailable *PreviewUnavailableError
			if !errors.As(err, &unavailable) || err.Error() != want {
				t.Fatalf("error = %T %v; want PreviewUnavailableError with %q", err, err, want)
			}
		})
	}
}

func TestFRUNSetupFullRankingStillWorksWithoutPreviewKey(t *testing.T) {
	e, _ := testEngine(t, []Offering{off("model@web", "model", "web", nil, false)}, nil,
		reply(`{"offering":"model@web",`+scores+`,"why":"A good fit.","basis":[]}`, ""))
	if _, err := e.RecommendWithLive(context.Background(), Request{Task: "Write a Go function"}, nil, false); err != nil {
		t.Fatalf("full ranking without Jev: %v", err)
	}
}
