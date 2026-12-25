package picker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// FeedbackRecommendationRequest adds HTTP-only references without changing
// the frozen ranking request used by the engine and evaluation suite.
type FeedbackRecommendationRequest struct {
	Request
	TaskID string `json:"task_id,omitempty"`
}

type FeedbackRecommendationResponse struct {
	*Response
	AnswerID string `json:"answer_id,omitempty"`
}

func ValidateFeedbackRecommendationRequest(r *FeedbackRecommendationRequest) error {
	if r.TaskID != "" && !taskIDRE.MatchString(r.TaskID) {
		return ErrBadTaskID
	}
	return ValidateRequest(&r.Request)
}

// Feedback is an explicit user preference, never a verdict or ranker input.
// Answer snapshots contain only references and selection status, not prompts,
// rationale, model output or traces. The local ledger uses the ask ledger's
// exclusive-link persistence pattern to dedupe even across processes.
type FeedbackAnswer struct {
	AnswerID string                    `json:"answer_id"`
	TaskID   string                    `json:"task_id,omitempty"`
	Audience string                    `json:"audience"`
	Rankings map[string][]FeedbackPick `json:"rankings"`
}

type FeedbackPick struct {
	Offering string `json:"offering"`
	Status   string `json:"status"`
}

type FeedbackRequest struct {
	AnswerID    string `json:"answer_id"`
	Priority    string `json:"priority"`
	Chosen      string `json:"chosen_offering"`
	Rationale   string `json:"rationale"`
	Author      string `json:"author"` // self-reported, not an authenticated Dan verdict
	Visibility  string `json:"visibility"`
	PreviewHash string `json:"preview_hash,omitempty"`
}

type FeedbackRecord struct {
	ID         string    `json:"id"`
	AnswerID   string    `json:"answer_id"`
	TaskID     string    `json:"task_id,omitempty"`
	Priority   string    `json:"priority"`
	Original   string    `json:"original_offering"`
	Chosen     string    `json:"chosen_offering"`
	Rationale  string    `json:"rationale"`
	Author     string    `json:"author"`
	Visibility string    `json:"visibility"`
	Kind       string    `json:"kind"` // always user_preference
	At         time.Time `json:"at,omitempty"`
}

type FeedbackPreview struct {
	Record   FeedbackRecord `json:"record"`
	Hash     string         `json:"preview_hash"`
	Audience string         `json:"audience"`
}

var (
	ErrFeedbackBadRequest = errors.New("invalid feedback request")
	ErrFeedbackPrivate    = errors.New("feedback cannot be shared with this audience")
	ErrFeedbackConflict   = errors.New("feedback already saved for this author and ranking")
	ErrFeedbackPreview    = errors.New("feedback changed; preview again before saving")
)

type FeedbackStore struct {
	Dir     string
	Engine  *Engine
	Sources string
}

func FeedbackDir() string {
	if d := os.Getenv("EYRIE_PICKER_FEEDBACK"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".eyrie", "picker", "feedback")
}

// RememberAnswer is called only for a completed HTTP recommendation.
func (s *FeedbackStore) RememberAnswer(req FeedbackRecommendationRequest, resp *FeedbackRecommendationResponse) error {
	if req.TaskID != "" && !taskIDRE.MatchString(req.TaskID) {
		return ErrFeedbackBadRequest
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	a := FeedbackAnswer{AnswerID: hex.EncodeToString(b), TaskID: req.TaskID, Audience: req.Audience, Rankings: map[string][]FeedbackPick{}}
	for key, picks := range resp.Rankings {
		for _, p := range picks {
			a.Rankings[key] = append(a.Rankings[key], FeedbackPick{p.Offering, p.Status})
		}
	}
	created, err := feedbackWriteOnce(filepath.Join(s.Dir, a.AnswerID), "answer.json", a)
	if err != nil {
		return err
	}
	if !created {
		return ErrFeedbackConflict
	}
	resp.AnswerID = a.AnswerID
	return nil
}

func (s *FeedbackStore) answer(id string) (*FeedbackAnswer, error) {
	if !requestIDRE.MatchString(id) {
		return nil, ErrFeedbackBadRequest
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, id, "answer.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrFeedbackBadRequest
	}
	if err != nil {
		return nil, err
	}
	var a FeedbackAnswer
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	if a.AnswerID != id {
		return nil, ErrFeedbackBadRequest
	}
	return &a, nil
}

func feedbackHash(r FeedbackRecord) string {
	r.At = time.Time{}
	b, _ := json.Marshal(r)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (s *FeedbackStore) Preview(ctx context.Context, req FeedbackRequest) (*FeedbackPreview, error) {
	a, err := s.answer(req.AnswerID)
	if err != nil {
		return nil, err
	}
	if !contains(RankingKeys, req.Priority) || (req.Visibility != "private" && req.Visibility != "team") {
		return nil, ErrFeedbackBadRequest
	}
	author, reason := strings.TrimSpace(req.Author), strings.TrimSpace(req.Rationale)
	if author == "" || len(author) > 100 || reason == "" || len(reason) > 4000 {
		return nil, ErrFeedbackBadRequest
	}
	picks := a.Rankings[req.Priority]
	if len(picks) == 0 || req.Chosen == picks[0].Offering {
		return nil, ErrFeedbackBadRequest
	}
	eligible := false
	for _, p := range picks {
		if p.Offering == req.Chosen && (p.Status == "ready" || p.Status == "needs_plan" || p.Status == "needs_setup") {
			eligible = true
		}
	}
	if !eligible {
		return nil, ErrFeedbackBadRequest
	}
	if req.Visibility == "team" {
		// Never widen an answer made with private observation/task context.
		if a.Audience != "team" {
			return nil, ErrFeedbackPrivate
		}
		cat, err := s.Engine.LoadCatalogMerged(ctx)
		if err != nil {
			return nil, err
		}
		observations := s.Engine.loadObservations(cat)
		g := newPrivateGate(observations)
		g.addPrivateWorkflowLessons(s.Engine.workflowLessons())
		// A private Nessie observation also restricts its node URL and any
		// fragment variant, even when the task has no source index.
		for _, ob := range observations {
			if ob.Visibility == "private" {
				g.addID(nessieNode(ob.ID))
				g.addID(nessieNode(ob.Source.Ref))
			}
		}
		if a.TaskID != "" {
			ts, err := LoadTaskSources(s.Sources, a.TaskID)
			if err != nil && !errors.Is(err, ErrNoTaskSources) {
				return nil, err
			}
			if ts != nil {
				for _, src := range ts.Sources {
					if src.Visibility == "private" || src.State != "ingested" {
						g.addID(src.Ref)
						g.addID(nessieNode(src.Ref))
					}
				}
			}
		}
		if g.leaksAny(reason, author, a.TaskID, req.Chosen, picks[0].Offering) {
			return nil, ErrFeedbackPrivate
		}
	}
	identity, _ := json.Marshal([]string{a.AnswerID, req.Priority, strings.ToLower(author)})
	id := sha256.Sum256(identity)
	r := FeedbackRecord{ID: hex.EncodeToString(id[:]), AnswerID: a.AnswerID, TaskID: a.TaskID, Priority: req.Priority, Original: picks[0].Offering, Chosen: req.Chosen, Rationale: reason, Author: author, Visibility: req.Visibility, Kind: "user_preference"}
	audience := "Dan's private view"
	if req.Visibility == "team" {
		audience = "Team view"
	}
	return &FeedbackPreview{Record: r, Hash: feedbackHash(r), Audience: audience}, nil
}

func (s *FeedbackStore) Save(ctx context.Context, req FeedbackRequest) (*FeedbackRecord, error) {
	p, err := s.Preview(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.PreviewHash == "" || req.PreviewHash != p.Hash {
		return nil, ErrFeedbackPreview
	}
	r := p.Record
	r.At = time.Now().UTC()
	dir := filepath.Join(s.Dir, r.AnswerID)
	mu := askLock(dir, r.ID)
	mu.Lock()
	defer mu.Unlock()
	created, err := feedbackWriteOnce(dir, "feedback-"+r.ID+".json", r)
	if err != nil {
		return nil, err
	}
	if !created {
		b, err := os.ReadFile(filepath.Join(dir, "feedback-"+r.ID+".json"))
		if err != nil {
			return nil, err
		}
		var prev FeedbackRecord
		if err := json.Unmarshal(b, &prev); err != nil {
			return nil, err
		}
		if feedbackHash(prev) != p.Hash {
			return nil, ErrFeedbackConflict
		}
		return &prev, nil
	}
	return &r, nil
}

// List projects every stored preference again before it reaches a viewer.
// A private record is omitted entirely, including its author and references.
func (s *FeedbackStore) List(ctx context.Context, id, audience string) ([]FeedbackRecord, error) {
	a, err := s.answer(id)
	if err != nil {
		return nil, err
	}
	out := []FeedbackRecord{}
	if audience != "dan" && a.Audience != "team" {
		return out, nil
	}
	entries, err := os.ReadDir(filepath.Join(s.Dir, id))
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "feedback-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.Dir, id, entry.Name()))
		if err != nil {
			return nil, err
		}
		var r FeedbackRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		if r.AnswerID != id {
			return nil, ErrFeedbackBadRequest
		}
		if audience != "dan" {
			if r.Visibility != "team" {
				continue
			}
			p, err := s.Preview(ctx, FeedbackRequest{AnswerID: id, Priority: r.Priority, Chosen: r.Chosen, Rationale: r.Rationale, Author: r.Author, Visibility: r.Visibility})
			if errors.Is(err, ErrFeedbackPrivate) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if feedbackHash(r) != p.Hash {
				return nil, ErrFeedbackBadRequest
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func feedbackWriteOnce(dir, name string, value any) (bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(dir, ".feedback-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := json.NewEncoder(f).Encode(value); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	err = os.Link(f.Name(), filepath.Join(dir, name))
	if err != nil && !errors.Is(err, os.ErrExist) {
		return false, err
	}
	created := err == nil
	d, err := os.Open(dir)
	if err != nil {
		return false, err
	}
	defer d.Close()
	return created, d.Sync()
}

var requestIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

var traceNodeRE = regexp.MustCompile(`(?:nessie:|node=)([a-f0-9-]{8,64})`)

func nessieNode(ref string) string {
	if m := traceNodeRE.FindStringSubmatch(strings.ToLower(strings.TrimSpace(ref))); m != nil {
		return m[1]
	}
	return ""
}

var askLocks sync.Map

func askLock(ledger, id string) *sync.Mutex {
	m, _ := askLocks.LoadOrStore(ledger+"|"+id, &sync.Mutex{})
	return m.(*sync.Mutex)
}
