package main

// Task 43 (ADR-0035): model repairs. The registry records a repair, a
// person's decision about its result and the workspace setting that allows
// training on stored data; the repair worker (workers/batch-worker) trains and
// compares (migration 0042). Nothing here trains or switches a model.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// trainingSettingResource: owner and admin update, ml_engineer and viewer read
// (packages/rbac-policy).
const trainingSettingResource = "training_setting"

const (
	candidateQuickFix = "quick_fix"
	candidateNewModel = "new_model"
	decisionApproved  = "approved"
	decisionRejected  = "rejected"
	maxRepairCost     = 1e12
)

// repairLimits: days per repair and pending repairs per tenant.
type repairLimits struct {
	MaxDays    int
	MaxWaiting int
}

func defaultRepairLimits() repairLimits { return repairLimits{MaxDays: 92, MaxWaiting: 3} }

// repairLimitsFromEnv reads REPAIR_MAX_DAYS (5-366) and REPAIR_MAX_WAITING (1-100).
func repairLimitsFromEnv() (repairLimits, error) {
	l := defaultRepairLimits()
	var err error
	if l.MaxDays, err = envInt("REPAIR_MAX_DAYS", l.MaxDays, 5, 366); err != nil {
		return l, err
	}
	l.MaxWaiting, err = envInt("REPAIR_MAX_WAITING", l.MaxWaiting, 1, 100)
	return l, err
}

// Repair mirrors openapi.yaml's Repair. Result is absent in a list.
type Repair struct {
	ID               string          `json:"id"`
	ModelID          string          `json:"model_id"`
	ModelVersionID   string          `json:"model_version_id"`
	From             string          `json:"from"`
	To               string          `json:"to"`
	Target           string          `json:"target"`
	Costs            json.RawMessage `json:"costs,omitempty"`
	Status           string          `json:"status"`
	ErrorCode        string          `json:"error_code,omitempty"`
	Best             string          `json:"best,omitempty"`
	Result           json.RawMessage `json:"result,omitempty"`
	Decision         string          `json:"decision,omitempty"`
	Chosen           string          `json:"chosen,omitempty"`
	CreatedVersionID string          `json:"created_version_id,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	StartedAt        *time.Time      `json:"started_at,omitempty"`
	FinishedAt       *time.Time      `json:"finished_at,omitempty"`
	DecidedAt        *time.Time      `json:"decided_at,omitempty"`
	FileExpiresAt    *time.Time      `json:"file_expires_at,omitempty"`
}

type RepairList struct {
	Repairs    []Repair `json:"repairs"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// TrainingSetting mirrors openapi.yaml's TrainingSetting.
type TrainingSetting struct {
	Enabled bool `json:"enabled"`
}

type repairRequest struct {
	From   *string            `json:"from"`
	To     *string            `json:"to"`
	Target *string            `json:"target"`
	Costs  map[string]float64 `json:"costs"`
}

type repairInput struct {
	From, To   string
	Target     string // "" = the version's only target
	Costs      map[string]float64
	MaxWaiting int
}

func (r repairRequest) validate(limits repairLimits, today time.Time) (repairInput, []fieldError) {
	in := repairInput{Costs: r.Costs, MaxWaiting: limits.MaxWaiting}
	var errs []fieldError
	from, fromOK := parseDay(r.From)
	if !fromOK {
		errs = append(errs, fieldError{Field: "from", Message: "from is required and must be a date (YYYY-MM-DD)"})
	}
	to, toOK := parseDay(r.To)
	if !toOK {
		errs = append(errs, fieldError{Field: "to", Message: "to is required and must be a date (YYYY-MM-DD)"})
	}
	if fromOK && toOK {
		switch {
		case to.Before(from):
			errs = append(errs, fieldError{Field: "to", Message: "to must not be before from"})
		case to.After(today):
			errs = append(errs, fieldError{Field: "to", Message: "to must not be in the future (UTC)"})
		case int(to.Sub(from).Hours()/24)+1 > limits.MaxDays:
			errs = append(errs, fieldError{Field: "to", Message: fmt.Sprintf("a repair covers at most %d days", limits.MaxDays)})
		}
		in.From, in.To = from.Format(dayLayout), to.Format(dayLayout)
	}
	if r.Target != nil {
		if in.Target = *r.Target; in.Target == "" || len(in.Target) > maxSpecName {
			errs = append(errs, fieldError{Field: "target", Message: "target must be the label of a performance_spec target"})
		}
	}
	return in, errs
}

// costNames are the kinds of mistake of each task, all or none of them given.
var costNames = map[string][]string{
	taskBinary:     {"missed_yes", "false_yes"},
	taskMulticlass: {"wrong"},
	taskRegression: {"per_unit_off"},
}

// resolveRepair checks the requested target and costs against the version's
// stored (normalized) performance_spec.
func resolveRepair(rawSpec []byte, in repairInput) (PerformanceTarget, []fieldError, error) {
	var spec PerformanceSpec
	if len(rawSpec) == 0 {
		return PerformanceTarget{}, nil, errNoPerformanceSpec
	}
	if err := json.Unmarshal(rawSpec, &spec); err != nil {
		return PerformanceTarget{}, nil, fmt.Errorf("model-registry-service: stored performance_spec: %w", err)
	}
	if in.Target == "" && len(spec.Targets) != 1 {
		return PerformanceTarget{}, []fieldError{{Field: "target", Message: "target is required: the version has more than one"}}, nil
	}
	for _, t := range spec.Targets {
		if in.Target != "" && t.Label != in.Target {
			continue
		}
		if in.Costs == nil {
			return t, nil, nil
		}
		names, sum := costNames[t.Task], 0.0
		bad := len(in.Costs) != len(names)
		for _, n := range names {
			c, ok := in.Costs[n]
			bad = bad || !ok || math.IsNaN(c) || c < 0 || c > maxRepairCost
			sum += c
		}
		if bad || sum <= 0 {
			return t, []fieldError{{Field: "costs", Message: "costs must have exactly " + strings.Join(names, " and ") +
				", 0 or more, not all 0"}}, nil
		}
		return t, nil, nil
	}
	return PerformanceTarget{}, []fieldError{{Field: "target", Message: "target must be the label of a performance_spec target"}}, nil
}

// repairResult is the part of a result the registry acts on.
type repairResult struct {
	Best       *string `json:"best"`
	Candidates []struct {
		Name   string   `json:"name"`
		Better bool     `json:"better"`
		CutOff *float64 `json:"cut_off"`
	} `json:"candidates"`
}

// approvedSpec returns the performance_spec of the version an approval
// creates: the old one, judged by the candidate's cut-off if it has one and
// the target has a score. errCandidateNotBetter unless the result says better.
func approvedSpec(rawResult, rawSpec []byte, target, candidate string) (json.RawMessage, error) {
	var res repairResult
	if err := json.Unmarshal(rawResult, &res); err != nil {
		return nil, fmt.Errorf("model-registry-service: stored repair result: %w", err)
	}
	for _, c := range res.Candidates {
		if c.Name != candidate || !c.Better {
			continue
		}
		var spec PerformanceSpec
		if err := json.Unmarshal(rawSpec, &spec); err != nil {
			return nil, fmt.Errorf("model-registry-service: stored performance_spec: %w", err)
		}
		for i := range spec.Targets {
			if t := &spec.Targets[i]; t.Label == target && t.Score != "" && c.CutOff != nil {
				t.Threshold = c.CutOff
			}
		}
		return json.Marshal(spec)
	}
	return nil, errCandidateNotBetter
}

type repairApproval struct {
	Candidate    string `json:"candidate"`
	VersionLabel string `json:"version_label"`
}

var (
	errNoPerformanceSpec  = errors.New("model-registry-service: the version has no performance_spec")
	errTrainingOff        = errors.New("model-registry-service: training on stored data is off")
	errTooManyRepairs     = errors.New("model-registry-service: too many waiting repairs")
	errRepairNotFinished  = errors.New("model-registry-service: the repair has no result")
	errRepairDecided      = errors.New("model-registry-service: the repair is already decided")
	errCandidateNotBetter = errors.New("model-registry-service: the candidate is not better")
	errRepairNoFile       = errors.New("model-registry-service: the repair has no approved new model")
	errRepairFileExpired  = errors.New("model-registry-service: the repair's file expired")
)

// writeRepairError maps the repository's errors; what names the missing thing.
func (h *handlers) writeRepairError(w http.ResponseWriter, err error, what string) {
	var invalid *specInvalidError
	switch {
	case errors.As(err, &invalid):
		writeValidationError(w, invalid.errs...)
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, what+" not found")
	case errors.Is(err, errNoPerformanceSpec):
		writeError(w, http.StatusConflict, "the version does not say which output has correct answers (performance_spec)")
	case errors.Is(err, errTrainingOff):
		writeError(w, http.StatusConflict, "training on stored data is turned off for this workspace")
	case errors.Is(err, errTooManyRepairs):
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("at most %d repairs may wait per workspace", h.repairLimits.MaxWaiting))
	case errors.Is(err, errRepairNotFinished):
		writeError(w, http.StatusConflict, "the repair has no result to decide about")
	case errors.Is(err, errRepairDecided):
		writeError(w, http.StatusConflict, "the repair is already approved or rejected")
	case errors.Is(err, errCandidateNotBetter):
		writeError(w, http.StatusConflict, "this candidate is not better than the current model")
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "a version with this label already exists")
	case errors.Is(err, errRepairNoFile):
		writeError(w, http.StatusConflict, "only an approved new model can be downloaded")
	case errors.Is(err, errRepairFileExpired):
		writeError(w, http.StatusGone, "the model file has been deleted (30 days)")
	default:
		if !writeSensitiveIfAuditRefused(w, err) {
			writeError(w, http.StatusInternalServerError, "internal error")
		}
	}
}

// CreateRepair handles POST /v1/models/{id}/versions/{version_id}/repairs.
func (h *handlers) CreateRepair(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, actionUpdate) {
		return
	}
	modelID, versionID, ok := versionPath(w, r)
	if !ok {
		return
	}
	var req repairRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be valid JSON"})
		return
	}
	in, errs := req.validate(h.repairLimits, utcToday(time.Now()))
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	job, err := h.repo.CreateRepair(r.Context(), principal.TenantID, modelID, versionID, in)
	if err != nil {
		h.writeRepairError(w, err, "model version")
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// ListRepairs handles GET /v1/models/{id}/versions/{version_id}/repairs, newest first.
func (h *handlers) ListRepairs(w http.ResponseWriter, r *http.Request) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, actionRead) {
		return
	}
	modelID, versionID, ok := versionPath(w, r)
	if !ok {
		return
	}
	cursor, ok := decodeJobCursor(r.URL.Query().Get("cursor"))
	if !ok {
		writeValidationError(w, fieldError{Field: "cursor", Message: "cursor is not valid"})
		return
	}
	repairs, next, err := h.repo.ListRepairs(r.Context(), principal.TenantID, modelID, versionID, 20, cursor)
	if err != nil {
		h.writeRepairError(w, err, "model version")
		return
	}
	out := RepairList{Repairs: append([]Repair{}, repairs...)}
	if next != nil {
		out.NextCursor = next.encode()
	}
	writeJSON(w, http.StatusOK, out)
}

// repairPath authorizes action and reads {id}.
func (h *handlers) repairPath(w http.ResponseWriter, r *http.Request, action string) (tenantID, id string, ok bool) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok || !h.authorize(w, principal, action) {
		return "", "", false
	}
	if id = r.PathValue("id"); !isValidUUID(id) {
		writeValidationError(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
		return "", "", false
	}
	return principal.TenantID, id, true
}

// GetRepair handles GET /v1/repairs/{id}.
func (h *handlers) GetRepair(w http.ResponseWriter, r *http.Request) {
	tenantID, id, ok := h.repairPath(w, r, actionRead)
	if !ok {
		return
	}
	job, err := h.repo.GetRepair(r.Context(), tenantID, id)
	if err != nil {
		h.writeRepairError(w, err, "repair")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// ApproveRepair handles POST /v1/repairs/{id}/approve: it adds the next model
// version. The company's own system still runs the old model until it is changed there.
func (h *handlers) ApproveRepair(w http.ResponseWriter, r *http.Request) {
	tenantID, id, ok := h.repairPath(w, r, actionUpdate)
	if !ok {
		return
	}
	var req repairApproval
	if err := decodeBody(w, r, &req); err != nil {
		writeValidationError(w, fieldError{Field: "body", Message: "request body must be valid JSON"})
		return
	}
	var errs []fieldError
	if req.Candidate != candidateQuickFix && req.Candidate != candidateNewModel {
		errs = append(errs, fieldError{Field: "candidate", Message: "candidate must be quick_fix or new_model"})
	}
	if strings.TrimSpace(req.VersionLabel) == "" {
		errs = append(errs, fieldError{Field: "version_label", Message: "version_label is required"})
	}
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	job, err := h.repo.ApproveRepair(r.Context(), tenantID, id, req.Candidate, req.VersionLabel)
	if err != nil {
		h.writeRepairError(w, err, "repair")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// RejectRepair handles POST /v1/repairs/{id}/reject; the worker deletes the file.
func (h *handlers) RejectRepair(w http.ResponseWriter, r *http.Request) {
	tenantID, id, ok := h.repairPath(w, r, actionUpdate)
	if !ok {
		return
	}
	job, err := h.repo.RejectRepair(r.Context(), tenantID, id)
	if err != nil {
		h.writeRepairError(w, err, "repair")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// DownloadRepairModel handles GET /v1/repairs/{id}/model: the approved new
// model's ONNX file. It holds patterns and words of the workspace's data, so a
// viewer may not download it.
func (h *handlers) DownloadRepairModel(w http.ResponseWriter, r *http.Request) {
	tenantID, id, ok := h.repairPath(w, r, actionUpdate)
	if !ok {
		return
	}
	content, err := h.repo.RepairModelFile(r.Context(), tenantID, id)
	if err != nil {
		h.writeRepairError(w, err, "repair")
		return
	}
	// At most 20 MiB, but a slow line may need longer than the server's 30 s.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="model-`+strings.ToLower(id)+`.onnx"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

// authorizeTraining checks the training_setting resource.
func (h *handlers) authorizeTraining(w http.ResponseWriter, r *http.Request, action string) (string, bool) {
	principal, ok := principalOrUnauthorized(w, r)
	if !ok {
		return "", false
	}
	if !h.rbac.Authorize(principal.Role, trainingSettingResource, action) {
		writeError(w, http.StatusForbidden, "forbidden")
		return "", false
	}
	return principal.TenantID, true
}

// GetTrainingSetting handles GET /v1/training-setting.
func (h *handlers) GetTrainingSetting(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.authorizeTraining(w, r, actionRead)
	if !ok {
		return
	}
	s, err := h.repo.GetTrainingSetting(r.Context(), tenantID)
	if err != nil {
		h.writeRepairError(w, err, "setting")
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// UpdateTrainingSetting handles PATCH /v1/training-setting.
func (h *handlers) UpdateTrainingSetting(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.authorizeTraining(w, r, actionUpdate)
	if !ok {
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeBody(w, r, &req); err != nil || req.Enabled == nil {
		writeValidationError(w, fieldError{Field: "enabled", Message: "enabled is required and must be true or false"})
		return
	}
	s, err := h.repo.SetTrainingSetting(r.Context(), tenantID, *req.Enabled)
	if err != nil {
		h.writeRepairError(w, err, "setting")
		return
	}
	writeJSON(w, http.StatusOK, s)
}
