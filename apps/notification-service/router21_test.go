package main

// Task 21 router and relay tests (SP-12–SP-14). kfake (in-process; NOT
// real Kafka) and disposable PostgreSQL scratch databases only.

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/notification-service/gen/eventsv1"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// SP-12, SP-13: per alert event every verified, enabled slack and pagerduty
// channel with a stored credential (PagerDuty verified by administrative
// confirmation included) gets exactly 1 dispatch and 1 attempt-1 outbox
// row; unverified or disabled get 0. The outbox payload decodes to
// NotificationDispatchEvent with SLACK / PAGERDUTY; the Task 20 event-id
// and record-key rules hold through the relay.
func TestSP12_SP13_RouteSlackAndPagerDuty(t *testing.T) {
	e := newRouterEnv(t)
	slack := e.f.providerChannel(e.keys, typeSlack, synthSlackURL, true, false)
	pd := e.f.providerChannel(e.keys, typePagerDuty, synthRoutingKey, true, false)
	unverified := e.f.providerChannel(e.keys, typeSlack, synthSlackURL, false, false)
	disabled := e.f.providerChannel(e.keys, typePagerDuty, synthRoutingKey2, true, true)
	al := e.f.alert()
	e.k.startRouter(t, e.router, nil, nil)
	ev := uuid4()
	rec := alertSpec{eventID: ev, tenant: e.f.tenant, alert: al}.record(t)
	e.k.produce(t, AlertsTopic, rec, rec) // the duplicate is a no-op
	waitFor(t, "routed", func() bool { return e.k.allCommitted(t, RouterGroup, AlertsTopic) })
	for id, want := range map[string]int{slack: 1, pd: 1, unverified: 0, disabled: 0} {
		if n := count(t, e.owner, `SELECT count(*) FROM notification_dispatches WHERE notification_channel_id = $1::uuid`, id); n != want {
			t.Fatalf("channel %s: %d dispatches, want %d", id, n, want)
		}
	}
	prod := &fakeProducer{}
	rl := &relay{db: relayPoolT(t), prod: prod, log: newTestLogger(&logBuffer{}), timeout: 5e9, dbTO: 5e9, maxIdle: 1e9, interval: 1e8}
	for id, ct := range map[string]eventsv1.NotificationChannelType{slack: eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK,
		pd: eventsv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_PAGERDUTY} {
		nid := delivery.NotificationID(ev, id)
		var payload []byte
		var attempt int
		var eid string
		if err := e.owner.QueryRow(context.Background(), `SELECT payload, attempt_number, event_id::text FROM notification_outbox WHERE notification_id = $1::uuid`, nid).Scan(&payload, &attempt, &eid); err != nil {
			t.Fatalf("outbox row: %s", errorClass(err))
		}
		var de eventsv1.NotificationDispatchEvent
		if err := proto.Unmarshal(payload, &de); err != nil || de.GetChannelType() != ct || attempt != 1 || eid != delivery.DispatchEventID(nid, 1) ||
			de.GetNotificationChannelId() != id || de.GetAlertId() != al {
			t.Fatalf("payload of %s: %v attempt=%d", id, de.GetChannelType(), attempt)
		}
		if containsCredential(string(payload)) {
			t.Fatal("the dispatch payload carries credential material")
		}
		if err := rl.deliver(context.Background(), outboxRow{eventID: eid, tenantID: e.f.tenant, notificationID: nid, attempt: 1, payload: payload}); err != nil {
			t.Fatalf("relay rejected the %v row: %v", ct, err)
		}
	}
	for _, r := range prod.produced() {
		var de eventsv1.NotificationDispatchEvent
		_ = proto.Unmarshal(r.Value, &de)
		if string(r.Key) != string(delivery.DispatchRecordKey(e.f.tenant, de.GetNotificationChannelId())) || r.Topic != DispatchTopic {
			t.Fatal("record key or topic rule broken")
		}
	}
	if len(prod.produced()) != 2 {
		t.Fatalf("%d records produced", len(prod.produced()))
	}
}

// SP-14: a slack or pagerduty channel row WITHOUT a stored credential
// (possible only for rows created before 0023) gets 0 dispatches: the
// router excludes it. Uses a scratch database where the row is inserted
// before 0023 is applied.
func TestSP14_CredentialLessChannelNeverRouted(t *testing.T) {
	needDB(t)
	db, _ := scratchDB(t)
	applyUpTo(t, db, "0023")
	owner := dbPool(t, db)
	f := newFixture(t, owner)
	keys, _ := testKeyring(t)
	bare := uuid4()
	mustExec(t, owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified) VALUES ($1::uuid, $2::uuid, 'slack', '{}'::jsonb, true)`, bare, f.tenant)
	bareP := uuid4()
	mustExec(t, owner, `INSERT INTO notification_channels (id, tenant_id, type, config, verified) VALUES ($1::uuid, $2::uuid, 'pagerduty', '{}'::jsonb, true)`, bareP, f.tenant)
	applyFile(t, db, "0023_notification_slack_pagerduty.sql")
	// r17: the later migrations too (0024 grants the service login it runs as).
	applyFrom(t, db, "0024")
	ok := f.providerChannel(keys, typePagerDuty, synthRoutingKey, true, false)
	u, p := routerCreds()
	app := connectAs(t, u, p, db)
	rt := &router{pool: app, log: newTestLogger(&logBuffer{}), timeout: 5e9, now: time.Now}
	al := f.alert()
	ev, err := decodeAlertEvent(alertSpec{tenant: f.tenant, alert: al}.record(t))
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.route(context.Background(), ev)
	if err != nil || res.Channels != 1 || res.New != 1 {
		t.Fatalf("route: %+v %v", res, err)
	}
	for id, want := range map[string]int{bare: 0, bareP: 0, ok: 1} {
		if n := count(t, owner, `SELECT count(*) FROM notification_dispatches WHERE notification_channel_id = $1::uuid`, id); n != want {
			t.Fatalf("%s: %d dispatches, want %d", id, n, want)
		}
	}
}

// SP-39 (static): no Slack URL or routing-key literal in this module's
// test code outside the one synthetic-credentials helper.
func TestSP39_NoCredentialLiteralsOutsideHelper(t *testing.T) {
	files, _ := filepath.Glob("*_test.go")
	// Credential-shaped Slack URLs: /services/<T…>/<B…>/<token> (D-S1).
	slackRE := regexp.MustCompile(`hooks\.slack\.com/services/[A-Z0-9]{9,}/[A-Z0-9]{9,}/[A-Za-z0-9]{20,}`)
	keyRE := regexp.MustCompile(`"[!-~]{32}"`)
	for _, f := range files {
		if f == "provider_testcreds_test.go" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if slackRE.MatchString(s) {
			t.Errorf("%s contains a Slack webhook URL literal", f)
		}
		for _, m := range keyRE.FindAllString(s, -1) {
			if strings.HasPrefix(m, `"synthPD`) {
				t.Errorf("%s contains a routing-key literal %s", f, m)
			}
		}
	}
}
