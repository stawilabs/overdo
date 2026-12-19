package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	commonv1 "buf.build/gen/go/antinvestor/common/protocolbuffers/go/common/v1"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/rs/xid"
	"google.golang.org/protobuf/proto"
)

// turnsEach is how many quick messages one person sends in talk: fewer than the
// service accepts from a person, and few enough that their daily share of the model
// is not touched.
const turnsEach = 4

// noticeable is how far behind its schedule the load may run without saying so.
const noticeable = 50 * time.Millisecond

type bench struct {
	*options

	out io.Writer

	fakes             *fakes
	server            *http.Server
	conn              *nats.Conn
	js                jetstream.JetStream
	db                *pgx.Conn
	tenant, partition string
	// usedBefore is what all people together had used of the model before a step.
	usedBefore int64
}

func newBench(ctx context.Context, o *options) (*bench, error) {
	b := &bench{options: o, out: os.Stdout, fakes: newFakes()}
	var ok bool
	if b.tenant, b.partition, ok = strings.Cut(o.tenancy, "/"); !ok {
		return nil, errors.New("-partition must be tenant/partition")
	}
	var err error
	if b.conn, err = nats.Connect(o.nats); err != nil {
		return nil, fmt.Errorf("connect to NATS: %w", err)
	}
	if b.js, err = jetstream.New(b.conn); err != nil {
		return nil, err
	}
	if b.db, err = pgx.Connect(ctx, o.database); err != nil {
		return nil, errors.New("connect to the database failed") // the error may hold the URL
	}
	if b.server, err = b.fakes.serve(ctx, o.listen); err != nil {
		return nil, err
	}
	b.fakes.modelTakes.Store(int64(o.modelTakes))
	b.fakes.sendTakes.Store(int64(o.sendTakes))
	return b, nil
}

func (b *bench) close() {
	_ = b.server.Close()
	_ = b.db.Close(context.Background())
	b.conn.Close()
}

func person(n int) string { return fmt.Sprintf("load-%07d", n) }

// message is one that a person sends.
type message struct {
	id, person, text string
	model            bool // whether reading it takes the model
	due, sent        time.Time
}

// publish puts m on the inbound queue, the way the notification service does.
func (b *bench) publish(m *message, twice bool) error {
	body, err := proto.Marshal(&notificationv1.Notification{
		Id: m.id, Type: "chat", Data: m.text, Source: &commonv1.ContactLink{ProfileId: m.person},
	})
	if err != nil {
		return err
	}
	out := &nats.Msg{Subject: b.inbound, Data: body, Header: nats.Header{
		"X-TENANT_ID": {b.tenant}, "X-PARTITION_ID": {b.partition},
	}}
	times := 1
	if twice {
		times = 2
	}
	for range times {
		if _, err = b.js.PublishMsgAsync(out); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
	}
	return nil
}

// send publishes messages at their times, whatever the service makes of it: one that
// falls behind gets no fewer. It returns how late the latest one was.
func (b *bench) send(ctx context.Context, messages []*message) (time.Duration, int, error) {
	var late time.Duration
	repeated := 0
	for _, m := range messages {
		if wait := time.Until(m.due); wait > 0 {
			select {
			case <-ctx.Done():
				return late, repeated, ctx.Err()
			case <-time.After(wait):
			}
		}
		m.sent = time.Now()
		late = max(late, m.sent.Sub(m.due))
		twice := rand.Float64() < b.repeats //nolint:gosec // nothing depends on it
		if twice {
			repeated++
		}
		if err := b.publish(m, twice); err != nil {
			return late, repeated, err
		}
	}
	select {
	case <-b.js.PublishAsyncComplete():
		return late, repeated, nil
	case <-time.After(b.patience):
		return late, repeated, errors.New("the queue did not confirm all messages")
	}
}

// await waits until each of keys was answered, and returns how many were not.
func (b *bench) await(ctx context.Context, keys []string) int {
	const look = 50 * time.Millisecond
	deadline := time.Now().Add(b.patience)
	for {
		open := keys[:0:0]
		for _, key := range keys {
			if _, ok := b.fakes.finished(key); !ok {
				open = append(open, key)
			}
		}
		if keys = open; len(keys) == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return len(keys)
		}
		time.Sleep(look)
	}
}

func idsOf(messages []*message) []string {
	ids := make([]string, 0, len(messages))
	for _, m := range messages {
		ids = append(ids, m.id)
	}
	return ids
}

// seed makes people who each have a timezone where it is late morning, so that
// nothing waits for the next day, and one goal with a step that is offered.
func (b *bench) seed(ctx context.Context) error {
	b.fakes.modelTakes.Store(0)
	b.fakes.sendTakes.Store(0)
	b.repeats = 0
	const lateMorning = 11
	zone := "Etc/GMT"
	if ahead := lateMorning - time.Now().UTC().Hour(); ahead > 0 {
		zone = fmt.Sprintf("Etc/GMT-%d", ahead) // these names count the other way
	} else if ahead < 0 {
		zone = fmt.Sprintf("Etc/GMT+%d", min(-ahead, 12)) //nolint:mnd // the last there is
	}
	began := time.Now()
	for _, text := range []string{sayTimezone + zone, sayGoal} {
		var messages []*message
		for n := range b.people {
			messages = append(
				messages,
				&message{id: xid.New().String(), person: person(b.from + n), text: text, due: began},
			)
		}
		if _, _, err := b.send(ctx, messages); err != nil {
			return err
		}
		if open := b.await(ctx, idsOf(messages)); open > 0 {
			return fmt.Errorf("%d of %d people got no answer within %s", open, b.people, b.patience)
		}
	}
	var inZone, ready int
	err := b.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE p.timezone = $3), count(*) FILTER (WHERE s.awaiting = 'accept')
		FROM conversation_states s LEFT JOIN user_preferences p USING (user_id)
		WHERE s.user_id BETWEEN $1 AND $2`, person(b.from), person(b.from+b.people-1), zone).
		Scan(&inZone, &ready)
	if err != nil {
		return err
	}
	if inZone != b.people || ready != b.people {
		return fmt.Errorf(
			"of %d people only %d have their timezone and %d were offered a step",
			b.people,
			inZone,
			ready,
		)
	}
	fmt.Fprintf(b.out, "seeded %d people in %s\n", b.people, time.Since(began).Round(time.Second))
	return nil
}

// plan returns the messages of a step, with the number of people it takes. Each person
// says yes and then asks three times. They start one after the other, so that what they
// say is mixed for most of the step. Those of other people need the model.
func (b *bench) plan(first, rate int) ([]*message, int) {
	total := int(float64(rate) * b.step.Minutes())
	withModel := int(float64(total) * b.modelShare)
	quick := (total - withModel) / turnsEach
	says := [turnsEach]string{"yes", "status", "help", "status"}
	apart := max(1, quick/turnsEach) // how many others start between two messages of a person
	var messages []*message
	for at := range quick + turnsEach*apart {
		for turn, text := range says {
			if n := at - turn*apart; n >= 0 && n < quick {
				messages = append(messages, &message{id: xid.New().String(), person: person(first + n), text: text})
			}
		}
	}
	others := (withModel + turnsEach - 1) / turnsEach
	for n := range withModel {
		m := &message{id: xid.New().String(), person: person(first + quick + n%others), text: saySmall, model: true}
		at := (n*len(messages))/withModel + rand.IntN(2) //nolint:gosec,mnd // any place will do
		at = min(at, len(messages))
		messages = append(messages[:at], append([]*message{m}, messages[at:]...)...)
	}
	start := time.Now().Add(time.Second)
	for i, m := range messages {
		m.due = start.Add(b.step * time.Duration(i) / time.Duration(len(messages)))
	}
	return messages, quick + others
}

func (b *bench) talk(ctx context.Context) error {
	rates, err := parseRates(b.rates)
	if err != nil {
		return err
	}
	fmt.Fprintln(b.out, "| offered/min | messages | repeats | replied | p50 | p95 | p99 | max | model p95 | "+
		"waiting at the end | replied/min |")
	fmt.Fprintln(b.out, "|---|---|---|---|---|---|---|---|---|---|---|")
	first := b.from
	failed := false
	for _, rate := range rates {
		messages, people := b.plan(first, rate)
		calls := b.fakes.modelCalls.Load()
		err = b.db.QueryRow(ctx, "SELECT coalesce(sum(calls), 0) FROM llm_usage").Scan(&b.usedBefore)
		if err != nil {
			return err
		}
		late, repeated, sendErr := b.send(ctx, messages)
		if sendErr != nil {
			return sendErr
		}
		waiting := b.waiting(ctx)
		open := b.await(ctx, idsOf(messages))
		b.drain(ctx)
		b.report(rate, messages, repeated, waiting)
		if late > noticeable {
			fmt.Fprintf(b.out, "note: the load itself ran up to %s behind\n", late.Round(time.Millisecond))
		}
		ok, checkErr := b.checkTurns(ctx, messages, first, people, b.fakes.modelCalls.Load()-calls)
		if checkErr != nil {
			return checkErr
		}
		failed = failed || !ok
		first += people
		if open > 0 {
			fmt.Fprintf(b.out, "stopped: %d messages had no reply %s after the step\n", open, b.patience)
			failed = true
			break
		}
	}
	fmt.Fprintf(b.out, "next unused person: %d; timers set: %d; model calls: %d\n",
		first, b.fakes.timers.Load(), b.fakes.modelCalls.Load())
	if failed {
		return errors.New("not all of it went well")
	}
	return nil
}

// drain waits for what comes after the last reply: the service noting that it was
// sent, and the repeats.
func (b *bench) drain(ctx context.Context) {
	const look = 200 * time.Millisecond
	for deadline := time.Now().Add(b.patience); b.waiting(ctx) > 0 && time.Now().Before(deadline); {
		time.Sleep(look)
	}
}

// waiting returns how many inbound messages are not done.
func (b *bench) waiting(ctx context.Context) int {
	stream, name, _ := strings.Cut(b.consumer, "/")
	consumer, err := b.js.Consumer(ctx, stream, name)
	if err != nil {
		return -1
	}
	info := consumer.CachedInfo()
	return int(info.NumPending) + info.NumAckPending //nolint:gosec // far below the limit
}

func (b *bench) report(rate int, messages []*message, repeated, waiting int) {
	var quick, model []time.Duration
	var last time.Time
	for _, m := range messages {
		at, ok := b.fakes.finished(m.id)
		if !ok {
			continue
		}
		if at.After(last) {
			last = at
		}
		// From when it should have been sent, so that a late load hides nothing.
		if took := at.Sub(m.due); m.model {
			model = append(model, took)
		} else {
			quick = append(quick, took)
		}
	}
	replied := len(quick) + len(model)
	ms := func(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
	const p50, p95, p99, p100 = 50, 95, 99, 100
	fmt.Fprintf(b.out, "| %d | %d | %d | %d | %s | %s | %s | %s | %s | %d | %.0f |\n",
		rate, len(messages), repeated, replied,
		ms(percentile(quick, p50)), ms(percentile(quick, p95)), ms(percentile(quick, p99)), ms(percentile(quick, p100)),
		ms(percentile(model, p95)), waiting, float64(replied)/last.Sub(messages[0].due).Minutes())
}

// checkTurns compares what the people said with what is stored, what they got and what
// the model was asked.
func (b *bench) checkTurns(ctx context.Context, messages []*message, first, people int, calls int64) (bool, error) {
	var severalAnswers, handedAgain, wrongCount int
	var yes, model int64
	var yeses []string
	said := map[string]int{}
	for _, m := range messages {
		different, again := b.fakes.sends(m.id)
		if different != 1 {
			severalAnswers++
		}
		handedAgain += again
		said[m.person]++
		if m.text == "yes" {
			yes++
			yeses = append(yeses, m.id)
		}
		if m.model {
			model++
		}
	}
	for who, n := range said {
		if b.fakes.received(who) != n {
			wrongCount++
		}
	}
	from, to := person(first), person(first+people-1)
	var closed, skipped, skippedYes int64
	err := b.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ('replied', 'deferred')),
		count(*) FILTER (WHERE intent = 'deferred'), count(*) FILTER (WHERE intent = 'deferred' AND message_id = ANY($2))
		FROM conversation_turns WHERE message_id = ANY($1)`, idsOf(messages), yeses).
		Scan(&closed, &skipped, &skippedYes)
	if err != nil {
		return false, err
	}
	// Any other event would be an effect that nobody asked for.
	var accepted, twice, used int64
	err = b.db.QueryRow(ctx, `SELECT coalesce(sum(n) FILTER (WHERE type = 'task.accepted'), 0),
		count(*) FILTER (WHERE n > 1), (SELECT coalesce(sum(calls), 0) FROM llm_usage) - $3
		FROM (SELECT user_id, type, count(*) AS n FROM events
			WHERE user_id BETWEEN $1 AND $2 GROUP BY user_id, type) t`, from, to, b.usedBefore).
		Scan(&accepted, &twice, &used)
	if err != nil {
		return false, err
	}
	reminders, wrongReminders, err := b.reminders(ctx, from, to)
	if err != nil {
		return false, err
	}
	ok := closed == int64(len(messages)) && severalAnswers == 0 && wrongCount == 0 && accepted == yes-skippedYes &&
		twice == 0 && reminders == accepted && wrongReminders == 0
	if b.crash {
		// A call that a dead pod made or was about to make is made again.
		ok = ok && calls >= model-skipped && used >= calls
	} else {
		ok = ok && skipped == 0 && calls == model && used == calls
	}
	verdict := "ok"
	if !ok {
		verdict = "WRONG"
	}
	fmt.Fprintf(b.out, "effects %s: %d messages, %d closed, %d skipped for a later one; %d without exactly one reply; "+
		"%d of %d people with more or fewer messages than they sent; %d yes, %d accepted; %d people with an event twice; "+
		"%d reminders, %d of them wrong; %d messages for the model, %d calls, %d counted; "+
		"%d replies handed over again with the same id\n",
		verdict, len(messages), closed, skipped, severalAnswers, wrongCount, len(said), yes, accepted, twice,
		reminders, wrongReminders, model, calls, used, handedAgain)
	return ok, nil
}

// reminders returns how many reminders of an agreed step these people have, and how
// many are not as they should be: set once, for the time of the acceptance, with a timer.
func (b *bench) reminders(ctx context.Context, from, to string) (int64, int64, error) {
	const look = 200 * time.Millisecond
	var all, wrong int64
	for deadline := time.Now().Add(b.patience); ; time.Sleep(look) {
		err := b.db.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE c.version <> 1 OR c.status <> 'scheduled'
				OR c.ingest_status <> 'done'
				OR c.agreed_at <> date_trunc('second', (e.payload->>'scheduled_at')::timestamptz))
			FROM checkins c JOIN events e ON e.goal_id = c.goal_id AND e.type = 'task.accepted'
			WHERE c.kind = 'block_start' AND c.user_id BETWEEN $1 AND $2`, from, to).Scan(&all, &wrong)
		if err != nil || wrong == 0 || time.Now().After(deadline) {
			return all, wrong, err
		}
	}
}

// fire has the check-in about a goal that stands still fired for each person, all at
// once. It is planned for days from now; the service takes a timer that goes off as
// the time it was set for. One whose goal saw something happen since it was planned is
// set for later instead of sent, also if that was within the same second.
func (b *bench) fire(ctx context.Context) error {
	rows, err := b.db.Query(ctx, `SELECT id, user_id, version FROM checkins WHERE kind = 'stalled_checkin'
		AND status = 'scheduled' AND user_id BETWEEN $1 AND $2`, person(b.from), person(b.from+b.people-1))
	if err != nil {
		return err
	}
	type checkin struct {
		ID, UserID string
		Version    int64
	}
	due, err := pgx.CollectRows(rows, pgx.RowToStructByPos[checkin])
	if err != nil {
		return err
	}
	if len(due) == 0 {
		return errors.New("these people have no check-in to fire")
	}
	ids, versions := make([]string, 0, len(due)), make([]int64, 0, len(due))
	began, repeated := time.Now(), 0
	for _, c := range due {
		body, _ := json.Marshal(map[string]any{"kind": "fire", "checkin_id": c.ID, "version": c.Version})
		times := 1
		if rand.Float64() < b.repeats { //nolint:gosec // nothing depends on it
			times, repeated = 2, repeated+1
		}
		for range times {
			if _, err = b.js.PublishAsync(b.jobs, body); err != nil {
				return err
			}
		}
		ids, versions = append(ids, c.ID), append(versions, c.Version)
	}
	var sent, later int
	for done := false; !done; done = sent+later == len(due) || time.Since(began) > b.patience {
		const look = 100 * time.Millisecond
		time.Sleep(look)
		err = b.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE c.status = 'sent'), count(*) FILTER (WHERE c.version > f.version)
			FROM checkins c JOIN unnest($1::text[], $2::bigint[]) f (id, version) USING (id)`, ids, versions).
			Scan(&sent, &later)
		if err != nil {
			return err
		}
	}
	took := time.Since(began)
	const repeats = 2 * time.Second
	time.Sleep(repeats)
	// Each one who is written to gets one message, and nobody else gets any.
	var written []string
	err = b.db.QueryRow(ctx, `SELECT coalesce(array_agg(user_id), '{}') FROM checkins
		WHERE id = ANY($1) AND status = 'sent'`, ids).Scan(&written)
	if err != nil {
		return err
	}
	wrong := 0
	for _, c := range due {
		want := 0
		if slices.Contains(written, c.UserID) {
			want = 1
		}
		if b.fakes.received(c.UserID) != want {
			wrong++
		}
	}
	fmt.Fprintf(b.out, "fired %d check-ins (%d of them twice) at once: %d sent, %d set for later; "+
		"%d people with more or fewer messages than that; "+
		"done after %s, %.0f a minute\n", len(due), repeated, sent, later, wrong, took.Round(time.Millisecond),
		float64(sent+later)/took.Minutes())
	if sent+later != len(due) || wrong > 0 {
		return errors.New("not all of it went well")
	}
	return nil
}
