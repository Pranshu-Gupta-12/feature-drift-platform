package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/feature-drift-platform/tools/local-dev-stack/demo/seeder/gen/eventsv1"
)

// The sample workspace. Fixed ids, so that preparing the demo twice finds
// the same rows instead of making a second workspace.
const (
	tenantID  = "0fdd9de0-0000-4000-8000-000000000001"
	userID    = "0fdd9de0-0000-4000-8000-000000000002"
	modelID   = "0fdd9de0-0000-4000-8000-000000000003"
	versionID = "0fdd9de0-0000-4000-8000-000000000004"
	ruleID    = "0fdd9de0-0000-4000-8000-000000000005"
	channelID = "0fdd9de0-0000-4000-8000-000000000006"
	keyID     = "0fdd9de0-0000-4000-8000-000000000007"

	workspaceName = "Demo workspace (sample data)"
	modelName     = "sample-card-fraud"

	featureSchema    = `{"amount":"number","account_age_days":"number","merchant_type":"string","card_present":"boolean"}`
	predictionSchema = `{"fraud_score":"number","is_fraud":"boolean"}`
	performanceSpec  = `{"targets":[{"label":"is_fraud","task":"binary","score":"fraud_score","positive":true,"threshold":0.5}]}`
)

const (
	window = 5 * time.Minute // the stream worker's window

	// Normal data: one hour, two days before the first start. Its own UTC day,
	// because a baseline reads one day of the archive.
	normalWindows   = 12
	normalPerWindow = 400

	// The earlier predictions the first chart shows: one day that ends at the
	// last full window. 200 per window keep the chance variation of PSI well
	// below the alert rule's 0.2.
	historyWindows   = 24 * 12
	historyPerWindow = 200

	// The change: none until 6 hours before the end, all of it from 4 hours on.
	changeStarts = 6 * time.Hour
	changeFull   = 4 * time.Hour

	liveInterval = window / historyPerWindow // 1.5 s
)

type prediction struct {
	Amount         float64
	AccountAgeDays float64
	MerchantType   string
	CardPresent    bool
	FraudScore     float64
	IsFraud        bool // the model's answer
	WasFraud       bool // what turned out to be true
}

var (
	merchants      = []string{"grocery", "restaurant", "online", "travel", "electronics"}
	normalMerchant = []float64{0.35, 0.25, 0.20, 0.10, 0.10}
	shiftMerchant  = []float64{0.20, 0.15, 0.25, 0.20, 0.20}
)

// invent makes up one prediction. change is 0 for normal traffic and 1 for
// the changed traffic: larger amounts, other shops, fewer cards present, and
// a model that is right less often. The account's age never changes.
func invent(r *rand.Rand, change float64) prediction {
	p := prediction{
		Amount:         round2(math.Exp(3.6 + 0.9*change + 0.8*r.NormFloat64())),
		AccountAgeDays: math.Floor(math.Exp(6.2 + 0.7*r.NormFloat64())),
		CardPresent:    r.Float64() < 0.7-0.2*change,
	}
	u, sum := r.Float64(), 0.0
	p.MerchantType = merchants[len(merchants)-1]
	for i := range merchants {
		sum += normalMerchant[i] + change*(shiftMerchant[i]-normalMerchant[i])
		if u < sum {
			p.MerchantType = merchants[i]
			break
		}
	}
	z := -2.5 + 0.012*math.Min(p.Amount, 400) + 0.7*r.NormFloat64()
	if !p.CardPresent {
		z += 0.8
	}
	if p.AccountAgeDays < 200 {
		z += 0.9
	}
	p.FraudScore = math.Round(1e4/(1+math.Exp(-z))) / 1e4
	p.IsFraud = p.FraudScore >= 0.5
	p.WasFraud = p.IsFraud
	if r.Float64() < 0.04+0.10*change {
		p.WasFraud = !p.IsFraud
	}
	return p
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// changeAt is how much of the change traffic at t carries, when the earlier
// predictions end at end.
func changeAt(t, end time.Time) float64 {
	before := end.Sub(t)
	switch {
	case before >= changeStarts:
		return 0
	case before <= changeFull:
		return 1
	}
	return float64(changeStarts-before) / float64(changeStarts-changeFull)
}

type sample struct {
	At time.Time
	prediction
}

// normalData is the hour the baseline is made from: noon to one o'clock UTC
// two days before now.
func normalData(now time.Time) []sample {
	d := now.UTC().AddDate(0, 0, -2)
	from := time.Date(d.Year(), d.Month(), d.Day(), 12, 0, 0, 0, time.UTC)
	return series(rand.New(rand.NewSource(1)), from, normalWindows, normalPerWindow, func(time.Time) float64 { return 0 })
}

// earlierPredictions is the day before now, up to the last full window.
func earlierPredictions(now time.Time) []sample {
	end := now.UTC().Truncate(window)
	return series(rand.New(rand.NewSource(2)), end.Add(-historyWindows*window), historyWindows, historyPerWindow,
		func(t time.Time) float64 { return changeAt(t, end) })
}

func series(r *rand.Rand, from time.Time, windows, perWindow int, change func(time.Time) float64) []sample {
	out := make([]sample, 0, windows*perWindow)
	step := window / time.Duration(perWindow)
	for i := 0; i < windows*perWindow; i++ {
		at := from.Add(time.Duration(i) * step)
		out = append(out, sample{At: at, prediction: invent(r, change(at))})
	}
	return out
}

// eventUUID is a UUID that depends only on the event's place in the sample, so
// writing the sample twice gives the same events.
func eventUUID(kind string, n int) string {
	s := sha256.Sum256([]byte(fmt.Sprintf("fddp-demo/%s/%d", kind, n)))
	b := s[:16]
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// example is p by the sample model's field names.
func (p prediction) example() example {
	return example{
		features: map[string]any{"amount": p.Amount, "account_age_days": p.AccountAgeDays,
			"merchant_type": p.MerchantType, "card_present": p.CardPresent},
		prediction: map[string]any{"fraud_score": p.FraudScore, "is_fraud": p.IsFraud},
		label:      map[string]any{"is_fraud": p.WasFraud},
	}
}

// event is one prediction as the ingestion service would publish it.
func event(kind string, n int, at time.Time, modelID, versionID string, x example) *eventsv1.PredictionEvent {
	t := timestamppb.New(at)
	return &eventsv1.PredictionEvent{
		Metadata:       &eventsv1.EventMetadata{EventId: eventUUID(kind, n), TenantId: tenantID, TraceId: traceID(kind), OccurredAt: t},
		ModelId:        modelID,
		ModelVersionId: versionID,
		Features:       fields(x.features),
		Prediction:     fields(x.prediction),
		GroundTruth:    &eventsv1.GroundTruth{Labels: fields(x.label), ObservedAt: t},
	}
}

func fields(m map[string]any) map[string]*eventsv1.FeatureValue {
	out := make(map[string]*eventsv1.FeatureValue, len(m))
	for name, v := range m {
		switch v := v.(type) {
		case float64:
			out[name] = &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_NumericValue{NumericValue: v}}
		case string:
			out[name] = &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_CategoricalValue{CategoricalValue: v}}
		case bool:
			out[name] = &eventsv1.FeatureValue{Kind: &eventsv1.FeatureValue_BooleanValue{BooleanValue: v}}
		}
	}
	return out
}

func traceID(kind string) string {
	s := sha256.Sum256([]byte("fddp-demo/" + kind))
	return hex.EncodeToString(s[:16])
}

// partitionKey is the ingestion service's key (its event.go): every version of
// one model shares a partition, so its predictions stay in order.
func partitionKey(modelID string) []byte {
	s := sha256.Sum256([]byte(tenantID + ":" + modelID))
	return []byte(hex.EncodeToString(s[:]))
}
