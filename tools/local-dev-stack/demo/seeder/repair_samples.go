package main

import (
	"math"
	"math/rand"
	"time"
)

// The models to try a repair on (Task 43, ADR-0035), one for each kind of
// answer. Each went on answering by its old rule after the invented world
// changed, so a new model trained on the later rows is better. They have
// predictions with correct answers only: no baseline, chart or alert.
type repairSample struct {
	modelID, versionID, name, about string
	features, outputs, spec         string
	invent                          func(r *rand.Rand, changed bool) example
}

// example is one prediction by field name: numbers, words and booleans.
type example struct{ features, prediction, label map[string]any }

const (
	// Ten days, an hour of each, before the normal data's day: the queue holds
	// everything in the order of time. The world changes after the first day.
	repairDays      = 10
	repairPerDay    = 600
	repairLastDay   = 3 // days before now
	repairDaysAsOld = 1
)

var repairSamples = []repairSample{
	{
		modelID: "0fdd9de0-0000-4000-8000-000000000011", versionID: "0fdd9de0-0000-4000-8000-000000000012",
		name: "sample-late-payment", about: "Yes or no: will this customer pay late?",
		features: `{"income":"number","amount":"number","months_as_customer":"number","home":"string","other_loan":"boolean"}`,
		outputs:  `{"late_risk":"number","pays_late":"boolean"}`,
		spec:     `{"targets":[{"label":"pays_late","task":"binary","score":"late_risk","positive":true,"threshold":0.5}]}`,
		invent:   latePayment,
	},
	{
		modelID: "0fdd9de0-0000-4000-8000-000000000013", versionID: "0fdd9de0-0000-4000-8000-000000000014",
		name: "sample-support-topic", about: "One of several groups: what is this message about?",
		features: `{"product":"string","words":"number","has_attachment":"boolean","months_as_customer":"number"}`,
		outputs:  `{"topic":"string"}`,
		spec:     `{"targets":[{"label":"topic","task":"multiclass"}]}`,
		invent:   supportTopic,
	},
	{
		modelID: "0fdd9de0-0000-4000-8000-000000000015", versionID: "0fdd9de0-0000-4000-8000-000000000016",
		name: "sample-house-price", about: "A number: what will this house sell for?",
		features: `{"area_m2":"number","rooms":"number","age_years":"number","district":"string","has_garden":"boolean"}`,
		outputs:  `{"price":"number"}`,
		spec:     `{"targets":[{"label":"price","task":"regression"}]}`,
		invent:   housePrice,
	},
}

func oneOf(r *rand.Rand, words ...string) string { return words[r.Intn(len(words))] }

// latePayment: at first a large amount for the income made people pay late;
// later it is renting with another loan, and being a new customer.
func latePayment(r *rand.Rand, changed bool) example {
	income := math.Round(math.Exp(7.8 + 0.4*r.NormFloat64()))
	amount := math.Round(income * (0.5 + 5.5*r.Float64()))
	months, home, other := math.Floor(120*r.Float64()), oneOf(r, "own", "rent", "family"), r.Float64() < 0.4

	z := -5 + 1.2*amount/income
	risk := math.Round(1e4/(1+math.Exp(-z))) / 1e4
	late := risk >= 0.5
	truth := late
	if changed {
		truth = home == "rent" && other || months < 10
	}
	if r.Float64() < 0.05 {
		truth = !truth
	}
	return example{
		features:   map[string]any{"income": income, "amount": amount, "months_as_customer": months, "home": home, "other_loan": other},
		prediction: map[string]any{"late_risk": risk, "pays_late": late},
		label:      map[string]any{"pays_late": truth},
	}
}

// supportTopic: the product used to say what a message is about; later new
// customers of the app ask about bills, and short website messages about parcels.
func supportTopic(r *rand.Rand, changed bool) example {
	product, words := oneOf(r, "app", "card", "website", "shop"), math.Floor(5+145*r.Float64())
	attachment, months := r.Float64() < 0.3, math.Floor(60*r.Float64())

	answer := map[string]string{"app": "technical", "card": "billing", "website": "account", "shop": "delivery"}[product]
	truth := answer
	if changed {
		switch {
		case product == "app" && months < 30:
			truth = "billing"
		case product == "website" && words < 80:
			truth = "delivery"
		case product == "card" && attachment:
			truth = "account"
		}
	}
	if r.Float64() < 0.05 {
		truth = oneOf(r, "technical", "billing", "account", "delivery")
	}
	return example{
		features:   map[string]any{"product": product, "words": words, "has_attachment": attachment, "months_as_customer": months},
		prediction: map[string]any{"topic": answer},
		label:      map[string]any{"topic": truth},
	}
}

// housePrice: prices rise in the centre and by the river, and fall in the hills.
func housePrice(r *rand.Rand, changed bool) example {
	area, age := math.Round(40+160*r.Float64()), math.Floor(80*r.Float64())
	rooms, district := math.Round(area/28+r.Float64()), oneOf(r, "centre", "river", "hills", "north")
	garden := r.Float64() < 0.4

	perM2 := map[string]float64{"centre": 4200, "river": 3300, "hills": 3600, "north": 2500}
	price := func(perM2 float64) float64 {
		p := area * perM2 * (1 - 0.003*age)
		if garden {
			p += 20000
		}
		return p
	}
	answer := math.Round(price(perM2[district]))
	now := perM2[district]
	if changed {
		now *= map[string]float64{"centre": 1.35, "river": 1.5, "hills": 0.8, "north": 1.05}[district]
	}
	return example{
		features:   map[string]any{"area_m2": area, "rooms": rooms, "age_years": age, "district": district, "has_garden": garden},
		prediction: map[string]any{"price": answer},
		label:      map[string]any{"price": math.Round(price(now) * (1 + 0.04*r.NormFloat64()))},
	}
}

// repairRow is row n of a repair sample made at now.
type repairRow struct {
	At time.Time
	example
}

func (s repairSample) rows(now time.Time) []repairRow {
	d := now.UTC().AddDate(0, 0, -repairLastDay-repairDays+1)
	first := time.Date(d.Year(), d.Month(), d.Day(), 12, 0, 0, 0, time.UTC)
	r := rand.New(rand.NewSource(5))
	out := make([]repairRow, 0, repairDays*repairPerDay)
	for day := 0; day < repairDays; day++ {
		for i := 0; i < repairPerDay; i++ {
			at := first.AddDate(0, 0, day).Add(time.Duration(i) * time.Hour / repairPerDay)
			out = append(out, repairRow{At: at, example: s.invent(r, day >= repairDaysAsOld)})
		}
	}
	return out
}
