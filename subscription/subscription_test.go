package subscription_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/Glingling/subscriptions-sumup/subscription"
	"github.com/Glingling/subscriptions-sumup/sumuptest"
)

var ctx = context.Background()

type invoice struct {
	ID        uint
	PaymentID string `gorm:"uniqueIndex"`
	Cents     int64
}

type world struct {
	*testing.T
	db     *gorm.DB
	api    *sumuptest.Server
	e      *subscription.Engine
	cfg    subscription.Config
	mu     sync.Mutex
	clock  time.Time
	events []string
	broken error // Hooks.Paid échoue
}

// open : SQLite, ou Postgres avec TEST_POSTGRES_DSN (un schéma par test).
func open(t *testing.T) *gorm.DB {
	t.Helper()
	conf := &gorm.Config{Logger: logger.Discard}
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "t.db")+"?_pragma=busy_timeout(5000)"), conf)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := db.DB()
		raw.SetMaxOpenConns(1) // une seule connexion : une requête hors transaction bloquerait
		t.Cleanup(func() { raw.Close() })
		return db
	}
	admin, err := gorm.Open(postgres.Open(dsn), conf)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(postgres.Open(dsn+" search_path="+schema), conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		for _, d := range []*gorm.DB{db, admin} {
			raw, _ := d.DB()
			raw.Close()
		}
	})
	return db
}

func setup(t *testing.T, change func(*subscription.Config)) *world {
	t.Helper()
	w := &world{T: t, db: open(t), api: sumuptest.New(t), clock: time.Date(2027, 1, 31, 10, 0, 0, 0, time.UTC)}
	if err := errors.Join(subscription.Migrate(w.db), w.db.AutoMigrate(&invoice{})); err != nil {
		t.Fatal(err)
	}
	w.cfg = subscription.Config{App: "test", ReturnURL: "https://app.example/sumup", Now: func() time.Time {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.clock
	}, Hooks: subscription.Hooks{
		Paid: func(tx *gorm.DB, sub *subscription.Subscription, p *subscription.Payment) error {
			if err := tx.Create(&invoice{PaymentID: p.ID, Cents: p.AmountCents}).Error; err != nil {
				return err
			}
			return w.broken
		},
		Event: func(_ context.Context, ev subscription.Event) {
			w.mu.Lock()
			defer w.mu.Unlock()
			k := string(ev.Kind)
			if ev.Unpaid {
				k += "!"
			}
			if ev.FirstCharge {
				k += "1"
			}
			w.events = append(w.events, k)
		},
	}}
	if change != nil {
		change(&w.cfg)
	}
	var err error
	if w.e, err = subscription.New(w.db, w.api.Client(), w.cfg); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) wait(d time.Duration) { w.mu.Lock(); defer w.mu.Unlock(); w.clock = w.clock.Add(d) }

func (w *world) at(y int, m time.Month, d, h int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clock = time.Date(y, m, d, h, 0, 0, 0, time.UTC)
}

func (w *world) sub() *subscription.Subscription {
	w.Helper()
	s, err := w.e.Get(ctx, "alice")
	if err != nil {
		w.Fatal(err)
	}
	return s
}

func (w *world) invoices() (n int64) { w.db.Model(&invoice{}).Count(&n); return }

func (w *world) tick() error { w.Helper(); return w.e.Tick(ctx) }

func (w *world) ok(err error) {
	w.Helper()
	if err != nil {
		w.Fatal(err)
	}
}

func (w *world) expect(status string, payments int, events string) {
	w.Helper()
	if s := w.sub(); s.Status != status || w.api.Payments() != payments || int(w.invoices()) != payments {
		w.Fatalf("état %s, %d débits, %d factures ; attendu %s, %d", s.Status, w.api.Payments(), w.invoices(), status, payments)
	}
	if got := strings.Join(w.events, " "); got != events {
		w.Fatalf("événements %q, attendus %q", got, events)
	}
}

var monthly = subscription.Offer{Plan: "pro", Description: "Abonnement", AmountCents: 990, Months: 1}

func (w *world) subscribe() {
	w.Helper()
	f, err := w.e.Subscribe(ctx, "alice", "a@example.com", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Paid {
		w.Fatalf("%s %v", st, err)
	}
}

func TestLifeOfASubscription(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.expect(subscription.Active, 1, "card paid")
	if _, err := w.e.Subscribe(ctx, "alice", "", monthly); !errors.Is(err, subscription.ErrAlreadySubscribed) {
		t.Fatal(err)
	}
	w.ok(w.tick())
	w.expect(subscription.Active, 1, "card paid")
	// Le 31 : 28 février, puis 31 mars.
	for i, want := range []string{"2027-02-28", "2027-03-31", "2027-04-30"} {
		s := w.sub()
		if got := s.PeriodEnd.UTC().Format(time.DateOnly); got != want {
			t.Fatalf("fin %s, attendue %s", got, want)
		}
		end := s.PeriodEnd.UTC()
		w.at(end.Year(), end.Month(), end.Day(), end.Hour()+1)
		w.ok(w.tick())
		w.ok(w.tick())
		if w.api.Payments() != i+2 {
			t.Fatalf("%d débits", w.api.Payments())
		}
	}
	w.ok(w.e.Cancel(ctx, "alice"))
	w.ok(w.e.Resume(ctx, "alice"))
	w.ok(w.e.Cancel(ctx, "alice"))
	s := w.sub()
	if !s.Open(w.clock, 0) || s.Status != subscription.Active {
		t.Fatalf("accès perdu avant la fin : %+v", s)
	}
	w.wait(32 * 24 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Ended, 4, "card paid paid paid paid canceled resumed canceled ended")
	if s = w.sub(); s.CardToken != "" || len(w.api.Cards("test-alice")) != 0 || s.Open(w.clock, 48*time.Hour) {
		t.Fatalf("carte gardée ou accès ouvert : %+v", s)
	}
	w.events = nil
	w.subscribe()
	w.expect(subscription.Active, 5, "card paid")
}

func TestDeclinedRenewalRetriesThenEnds(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.events = nil
	w.api.Set(sumuptest.Mode{Decline: true})
	w.at(2027, 2, 28, 11)
	for _, d := range []time.Duration{24, 72, 120} {
		w.ok(w.tick())
		w.ok(w.tick()) // rien avant l'échéance suivante
		s := w.sub()
		if s.Status != subscription.PastDue || s.NextChargeAt.UTC().Sub(w.clock) != d*time.Hour {
			t.Fatalf("%+v", s)
		}
		w.wait(d * time.Hour)
	}
	w.ok(w.tick())
	w.expect(subscription.Ended, 1, "refused refused refused ended!")
}

// La carte est débitée mais la réponse se perd, puis SumUp est injoignable.
func TestLostAnswerIsNeverChargedTwice(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	before := w.api.Checkouts()
	w.api.Set(sumuptest.Mode{LoseAnswer: true})
	_ = w.tick()
	w.api.Set(sumuptest.Mode{Down: http.StatusBadGateway})
	for range 5 {
		w.wait(12 * time.Hour)
		_ = w.tick()
	}
	w.api.Set(sumuptest.Mode{})
	w.wait(time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Active, 2, "card paid paid")
	if n := w.api.Checkouts() - before; n != 1 {
		t.Fatalf("%d checkouts", n)
	}
}

// Panne ou clé révoquée pendant des jours : jamais un refus de carte.
func TestOutageIsNotARefusal(t *testing.T) {
	for _, m := range []sumuptest.Mode{{Down: 503}, {Down: 401}, {Down: 429}, {Reject: 403}, {Reject: 500}} {
		w := setup(t, nil)
		w.subscribe()
		w.at(2027, 2, 28, 11)
		w.api.Set(m)
		for range 4 {
			if w.tick() == nil {
				t.Fatalf("%+v : panne tue", m)
			}
			w.wait(5 * time.Hour)
		}
		if s := w.sub(); s.Attempts != 0 || s.Status != subscription.Active || s.CardToken == "" {
			t.Fatalf("%+v : %+v", m, s)
		}
		w.api.Set(sumuptest.Mode{})
		w.ok(w.tick())
		w.expect(subscription.Active, 2, "card paid paid")
	}
}

// Au-delà d'un jour non plus, que la panne empêche de créer le checkout, de le
// débiter, ou que le worker soit resté arrêté.
func TestLongOutageIsNotARefusal(t *testing.T) {
	for _, m := range []sumuptest.Mode{{Down: 401}, {Down: 503}, {Reject: 500}} {
		for _, hours := range []int{25, 24 * 6} {
			w := setup(t, nil)
			w.subscribe()
			w.at(2027, 2, 28, 11)
			before := w.api.Checkouts()
			w.api.Set(m)
			_ = w.tick()
			w.wait(time.Duration(hours) * time.Hour)
			_ = w.tick()
			w.wait(time.Hour)
			w.api.Set(sumuptest.Mode{})
			w.ok(w.tick())
			w.expect(subscription.Active, 2, "card paid paid")
			if s := w.sub(); s.Attempts != 0 || w.api.Checkouts()-before != 1 {
				t.Fatalf("%+v %d h : %+v, %d checkouts", m, hours, s, w.api.Checkouts()-before)
			}
		}
	}
}

// Après une longue panne, la banque a de nouveau un jour entier pour répondre.
func TestSilentBankAfterALongOutage(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{Down: 503})
	_ = w.tick()
	w.wait(48 * time.Hour)
	w.api.Set(sumuptest.Mode{Processing: true})
	w.ok(w.tick())
	w.wait(12 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Active, 1, "card paid")
	w.wait(13 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.PastDue, 1, "card paid refused")
}

// Refus sans FAILED, ou banque qui exige le client : le checkout est fermé avant
// l'essai suivant.
func TestRefusalClosesTheCheckout(t *testing.T) {
	for _, m := range []sumuptest.Mode{{Reject: 402}, {NeedsPayer: true}, {Decline: true}} {
		w := setup(t, nil)
		w.subscribe()
		w.at(2027, 2, 28, 11)
		w.api.Set(m)
		w.ok(w.tick())
		w.expect(subscription.PastDue, 1, "card paid refused")
		ps, err := w.e.Payments(ctx, "alice")
		w.ok(err)
		if ps[0].Status != subscription.Failed || w.api.Status(ps[0].CheckoutID) != "EXPIRED" {
			t.Fatalf("%+v : %s", ps[0], w.api.Status(ps[0].CheckoutID))
		}
		// Une autre carte reprend le retard aussitôt.
		w.api.Set(sumuptest.Mode{})
		f, err := w.e.ChangeCard(ctx, "alice", "")
		w.ok(err)
		w.api.Fill(f.CheckoutID)
		w.ok(w.e.Notified(ctx, f.CheckoutID))
		w.expect(subscription.Active, 2, "card paid refused card paid")
		if c := w.api.Cards("test-alice"); len(c) != 1 || c[0] != w.sub().CardToken {
			t.Fatalf("cartes %v", c)
		}
	}
}

func TestSilentBankIsClosedAfterADay(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{Processing: true})
	w.ok(w.tick())
	w.wait(12 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Active, 1, "card paid")
	w.wait(13 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.PastDue, 1, "card paid refused")
}

func TestFirstChargeRefused(t *testing.T) {
	w := setup(t, nil)
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	w.api.Set(sumuptest.Mode{Decline: true})
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Failed {
		t.Fatalf("%s %v", st, err)
	}
	w.expect(subscription.Ended, 0, "card ended!1")
}

// SumUp refuse de créer le checkout : un refus, pas une attente sans fin.
func TestRejectedCheckoutIsARefusal(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{NoCheckout: 422})
	w.ok(w.tick())
	w.expect(subscription.PastDue, 1, "card paid refused")
	if _, _, err := w.e.Charge(ctx, "alice", subscription.Quote{AmountCents: 100}, false); !errors.Is(err, subscription.ErrRefused) {
		t.Fatal(err)
	}
	w.api.Set(sumuptest.Mode{})
	w.wait(25 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Active, 2, "card paid refused paid")

	// Une panne à la création n'en est toujours pas un.
	w = setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{NoCheckout: 503})
	if w.tick() == nil {
		t.Fatal("panne tue")
	}
	w.expect(subscription.Active, 1, "card paid")
}

// Un checkout que SumUp ne connaît plus bloque un jour, pas pour toujours.
func TestVanishedCheckout(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{Processing: true})
	w.ok(w.tick())
	ps, _ := w.e.Payments(ctx, "alice")
	w.api.Set(sumuptest.Mode{})
	w.api.Forget(ps[0].CheckoutID)
	w.wait(12 * time.Hour)
	if w.tick() == nil {
		t.Fatal("disparition tue")
	}
	w.expect(subscription.Active, 1, "card paid")
	w.wait(13 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.PastDue, 1, "card paid refused")
	w.wait(25 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Active, 2, "card paid refused paid")

	// Un formulaire disparu expire, et n'empêche pas de supprimer le compte.
	f, err := w.e.ChangeCard(ctx, "alice", "")
	w.ok(err)
	w.api.Forget(f.CheckoutID)
	w.wait(2 * time.Hour)
	w.ok(w.tick())
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Expired {
		t.Fatalf("%s %v", st, err)
	}
	f, err = w.e.ChangeCard(ctx, "alice", "")
	w.ok(err)
	w.api.Forget(f.CheckoutID)
	w.ok(w.e.Close(ctx, "alice"))
}

// Enchaîner des cartes refusées ne repousse pas la fin de l'abonnement.
func TestRefusedNewCardsDoNotExtend(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{Decline: true})
	w.ok(w.tick())
	for _, d := range []time.Duration{24, 72, 120} {
		before := w.sub()
		for range 3 {
			w.wait(time.Hour)
			f, err := w.e.ChangeCard(ctx, "alice", "")
			w.ok(err)
			w.api.Fill(f.CheckoutID)
			w.ok(w.e.Notified(ctx, f.CheckoutID))
			if s := w.sub(); s.Status != subscription.PastDue || s.Attempts != before.Attempts || !s.NextChargeAt.Equal(*before.NextChargeAt) {
				t.Fatalf("avant %+v, après %+v", before, s)
			}
		}
		w.wait((d - 3) * time.Hour)
		w.ok(w.tick())
	}
	if s := w.sub(); s.Status != subscription.Ended {
		t.Fatalf("%+v", s)
	}
}

// Le refus de la nouvelle carte peut arriver plus tard, dans une autre passe : le
// dernier essai prévu reste dû, à sa date.
func TestLateRefusalOfANewCardKeepsTheSchedule(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{Decline: true})
	for _, d := range []time.Duration{24, 72, 1} {
		w.ok(w.tick())
		w.wait(d * time.Hour)
	}
	before := w.sub()
	if before.Attempts != 3 {
		t.Fatalf("%+v", before)
	}
	w.api.Set(sumuptest.Mode{Processing: true})
	f, err := w.e.ChangeCard(ctx, "alice", "")
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	w.ok(w.e.Notified(ctx, f.CheckoutID))
	w.api.Set(sumuptest.Mode{Decline: true})
	w.wait(time.Hour)
	w.ok(w.tick())
	if s := w.sub(); s.Status != subscription.PastDue || s.Attempts != 3 || !s.NextChargeAt.Equal(*before.NextChargeAt) {
		t.Fatalf("avant %+v, après %+v", before, s)
	}
	w.wait(118 * time.Hour)
	w.ok(w.tick())
	if s := w.sub(); s.Status != subscription.Ended || s.PlannedChargeAt != nil {
		t.Fatalf("%+v", s)
	}
}

func TestReplacementCardNotSaved(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	old := w.sub().CardToken
	w.api.Set(sumuptest.Mode{LoseCard: true})
	f, err := w.e.ChangeCard(ctx, "alice", "")
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	if _, err := w.e.Confirm(ctx, "alice", f.PaymentID); !errors.Is(err, subscription.ErrCardNotSaved) {
		t.Fatal(err)
	}
	if s := w.sub(); s.CardToken != old || s.Status != subscription.Active {
		t.Fatalf("%+v", s)
	}
}

func TestCardNotSaved(t *testing.T) {
	w := setup(t, nil)
	w.api.Set(sumuptest.Mode{LoseCard: true})
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	if _, err := w.e.Confirm(ctx, "alice", f.PaymentID); !errors.Is(err, subscription.ErrCardNotSaved) {
		t.Fatal(err)
	}
	w.wait(2 * time.Hour)
	w.ok(w.tick())
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Failed {
		t.Fatalf("%s %v", st, err)
	}
	w.expect(subscription.None, 0, "")
}

// Le client a lu « refusé » : une carte gardée en retard ne démarre rien.
func TestCardSavedAfterRefusal(t *testing.T) {
	w := setup(t, nil)
	w.api.Set(sumuptest.Mode{LoseCard: true})
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	if _, err := w.e.Confirm(ctx, "alice", f.PaymentID); !errors.Is(err, subscription.ErrCardNotSaved) {
		t.Fatal(err)
	}
	w.api.Set(sumuptest.Mode{})
	w.api.SaveCard(f.CheckoutID)
	w.ok(w.e.Notified(ctx, f.CheckoutID))
	w.wait(50 * time.Minute)
	w.ok(w.tick())
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Failed {
		t.Fatalf("%s %v", st, err)
	}
	if n := w.api.Payments(); n != 0 {
		t.Fatalf("%d débits après un refus", n)
	}
	w.expect(subscription.None, 0, "")
	w.subscribe() // et le client peut recommencer
	if n := w.api.Payments(); n != 1 {
		t.Fatalf("%d débits", n)
	}
}

// Même retard à un changement de carte : l'ancienne reste en service.
func TestReplacementSavedAfterRefusal(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	old := w.sub().CardToken
	w.api.Set(sumuptest.Mode{LoseCard: true})
	f, err := w.e.ChangeCard(ctx, "alice", "")
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	if _, err := w.e.Confirm(ctx, "alice", f.PaymentID); !errors.Is(err, subscription.ErrCardNotSaved) {
		t.Fatal(err)
	}
	w.api.Set(sumuptest.Mode{})
	w.api.SaveCard(f.CheckoutID)
	w.wait(50 * time.Minute)
	w.ok(w.tick())
	if s := w.sub(); s.CardToken != old || s.Status != subscription.Active {
		t.Fatalf("%+v", s)
	}
}

// Une notification arrivée avant la carte ne condamne pas le paiement.
func TestNotifiedBeforeCardSaved(t *testing.T) {
	w := setup(t, nil)
	w.api.Set(sumuptest.Mode{LoseCard: true})
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	if err := w.e.Notified(ctx, f.CheckoutID); !errors.Is(err, subscription.ErrCardNotSaved) {
		t.Fatal(err)
	}
	w.api.Set(sumuptest.Mode{})
	w.api.SaveCard(f.CheckoutID)
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Paid {
		t.Fatalf("%s %v", st, err)
	}
	if n := w.api.Payments(); n != 1 {
		t.Fatalf("%d débits", n)
	}
}

func TestPaymentByCheckout(t *testing.T) {
	w := setup(t, nil)
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	p, err := w.e.PaymentByCheckout(ctx, "alice", f.CheckoutID)
	if err != nil || p.ID != f.PaymentID {
		t.Fatalf("%+v %v", p, err)
	}
	for _, q := range [][2]string{{"bob", f.CheckoutID}, {"alice", "inconnu"}, {"alice", ""}} {
		if p, err := w.e.PaymentByCheckout(ctx, q[0], q[1]); p != nil || !errors.Is(err, subscription.ErrUnknownPayment) {
			t.Fatalf("%v : %+v %v", q, p, err)
		}
	}
}

// L'app n'arrive pas à appliquer un paiement : tout est annulé, puis repris.
func TestHookFailureRollsBack(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.broken = errors.New("base pleine")
	if w.tick() == nil {
		t.Fatal("erreur tue")
	}
	if s := w.sub(); w.invoices() != 1 || s.PeriodEnd.UTC().Month() != 2 || s.Status != subscription.Active {
		t.Fatalf("appliqué à moitié : %+v", s)
	}
	w.broken = nil
	w.wait(time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Active, 2, "card paid paid")
}

// Webhook, retour du client et passes, en même temps et sur deux moteurs.
func TestConcurrentCallsChargeOnce(t *testing.T) {
	w := setup(t, nil)
	other, err := subscription.New(w.db, w.api.Client(), w.cfg)
	w.ok(err)
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	storm := func() {
		var g sync.WaitGroup
		for i := range 12 {
			g.Add(1)
			go func() {
				defer g.Done()
				e := []*subscription.Engine{w.e, other}[i%2]
				if i%3 == 0 {
					_ = e.Tick(ctx)
				} else if i%3 == 1 {
					_ = e.Notified(ctx, f.CheckoutID)
				} else {
					_, _ = e.Confirm(ctx, "alice", f.PaymentID)
				}
			}()
		}
		g.Wait()
	}
	storm()
	w.expect(subscription.Active, 1, "card paid")
	w.at(2027, 2, 28, 11)
	storm()
	w.ok(w.tick())
	w.expect(subscription.Active, 2, "card paid paid")
}

func TestOneOffPaymentsAndCharges(t *testing.T) {
	w := setup(t, nil)
	f, err := w.e.OpenPayment(ctx, "alice", subscription.Quote{AmountCents: 500, Description: "Crédits", Meta: "50"})
	w.ok(err)
	if st, err := w.e.Confirm(ctx, "alice", f.PaymentID); err != nil || st != subscription.Pending {
		t.Fatalf("%s %v", st, err)
	}
	if _, err := w.e.Confirm(ctx, "bob", f.PaymentID); !errors.Is(err, subscription.ErrUnknownPayment) {
		t.Fatal(err)
	}
	w.api.Fill(f.CheckoutID)
	st, err := w.e.Confirm(ctx, "alice", f.PaymentID)
	if err != nil || st != subscription.Paid {
		t.Fatalf("%s %v", st, err)
	}
	w.expect(subscription.None, 1, "paid")

	if _, _, err := w.e.Charge(ctx, "alice", subscription.Quote{AmountCents: 100}, false); !errors.Is(err, subscription.ErrNoCard) {
		t.Fatal(err)
	}
	w.subscribe()
	end := *w.sub().PeriodEnd
	p, _, err := w.e.Charge(ctx, "alice", subscription.Quote{AmountCents: 300, Meta: "option"}, false)
	if err != nil || p.Status != subscription.Paid || !w.sub().PeriodEnd.Equal(end) {
		t.Fatalf("%+v %v", p, err)
	}
	w.api.Set(sumuptest.Mode{Decline: true})
	if _, _, err := w.e.Charge(ctx, "alice", subscription.Quote{AmountCents: 300}, true); !errors.Is(err, subscription.ErrRefused) {
		t.Fatal(err)
	}
	if s := w.sub(); s.Status != subscription.Active || s.Attempts != 0 {
		t.Fatalf("%+v", s)
	}
	// La banque veut le client : il a un moment, sans second débit entre-temps.
	w.api.Set(sumuptest.Mode{NeedsPayer: true})
	p, next, err := w.e.Charge(ctx, "alice", subscription.Quote{AmountCents: 300}, true)
	if err != nil || next == nil || next.URL == "" || p.Status != subscription.Pending {
		t.Fatalf("%+v %+v %v", p, next, err)
	}
	w.api.Set(sumuptest.Mode{})
	w.wait(15 * time.Minute)
	w.ok(w.tick())
	if _, _, err := w.e.Charge(ctx, "alice", subscription.Quote{AmountCents: 300}, true); !errors.Is(err, subscription.ErrInProgress) {
		t.Fatal(err)
	}
	w.wait(30 * time.Minute)
	w.ok(w.tick())
	w.expect(subscription.Active, 3, "paid card paid paid")
}

func TestQuoteFreePeriodAndNewOffer(t *testing.T) {
	due := int64(0)
	w := setup(t, func(c *subscription.Config) {
		c.Hooks.Quote = func(_ context.Context, s *subscription.Subscription) (subscription.Quote, error) {
			return subscription.Quote{AmountCents: due, Meta: s.Plan}, nil
		}
	})
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	_, err = w.e.Confirm(ctx, "alice", f.PaymentID)
	w.ok(err)
	if s := w.sub(); s.Status != subscription.Active || w.api.Payments() != 0 || w.invoices() != 1 {
		t.Fatalf("période offerte : %+v", s)
	}
	due = 1234
	w.ok(w.e.SetOffer(ctx, "alice", subscription.Offer{Plan: "an", AmountCents: 1, Months: 12}))
	w.at(2027, 2, 28, 11)
	w.ok(w.tick())
	ps, _ := w.e.Payments(ctx, "alice")
	if s := w.sub(); ps[0].AmountCents != 1234 || ps[0].Meta != "an" || s.PeriodEnd.UTC().Format(time.DateOnly) != "2028-02-28" && s.PeriodEnd.UTC().Format(time.DateOnly) != "2028-02-29" {
		t.Fatalf("%+v %+v", ps[0], s)
	}
}

func TestAbandonedFormAndClose(t *testing.T) {
	w := setup(t, func(c *subscription.Config) { c.CardCheckCents = 990 })
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.wait(61 * time.Minute)
	w.ok(w.tick())
	if w.api.Status(f.CheckoutID) != "EXPIRED" || w.sub().Status != subscription.None {
		t.Fatal("formulaire encore ouvert")
	}
	w.subscribe()
	f, err = w.e.ChangeCard(ctx, "alice", "")
	w.ok(err)
	w.ok(w.e.Close(ctx, "alice"))
	w.expect(subscription.Ended, 1, "card paid ended")
	if w.api.Status(f.CheckoutID) != "EXPIRED" || len(w.api.Cards("test-alice")) != 0 {
		t.Fatal("compte fermé à moitié")
	}
	w.wait(90 * 24 * time.Hour)
	w.ok(w.tick())
	w.expect(subscription.Ended, 1, "card paid ended")
}

func TestCancelDuringAnUnknownCharge(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	w.api.Set(sumuptest.Mode{Reject: 500})
	_ = w.tick()
	w.api.Set(sumuptest.Mode{})
	w.ok(w.e.Cancel(ctx, "alice"))
	w.expect(subscription.Ended, 1, "card paid canceled ended")
}

func TestWebhook(t *testing.T) {
	w := setup(t, nil)
	f, err := w.e.Subscribe(ctx, "alice", "", monthly)
	w.ok(err)
	w.api.Fill(f.CheckoutID)
	post := func(body string) int {
		rec := httptest.NewRecorder()
		w.e.Webhook().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rec.Code
	}
	for body, want := range map[string]int{`{`: 400, `{"id":"../x"}`: 400, `{"id":"inconnu"}`: 204} {
		if got := post(body); got != want {
			t.Fatalf("%s : %d", body, got)
		}
	}
	w.api.Set(sumuptest.Mode{Down: 503})
	if got := post(`{"id":"` + f.CheckoutID + `"}`); got != 500 {
		t.Fatal(got)
	}
	w.api.Set(sumuptest.Mode{})
	for range 2 {
		if got := post(`{"event_type":"CHECKOUT_STATUS_CHANGED","id":"` + f.CheckoutID + `"}`); got != 204 {
			t.Fatal(got)
		}
	}
	w.expect(subscription.Active, 1, "card paid")
}

// Verrou périmé (processus figé trop longtemps) : un paiement déjà appliqué par
// un autre ne l'est pas une seconde fois.
func TestAppliedOnceEvenWithoutTheLock(t *testing.T) {
	w := setup(t, nil)
	w.subscribe()
	w.at(2027, 2, 28, 11)
	// Le paiement est marqué payé par ailleurs avant d'être appliqué ici.
	w.ok(w.db.Callback().Update().Before("gorm:update").Register("other", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok && m["checkout_id"] != nil {
			m["status"] = subscription.Paid
		}
	}))
	if w.tick() == nil {
		t.Fatal("double application tue")
	}
	if n := w.invoices(); n != 1 {
		t.Fatalf("%d factures", n)
	}
}
