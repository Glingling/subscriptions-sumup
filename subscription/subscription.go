// Package subscription tient des abonnements payés par carte chez SumUp, qui ne
// connaît que des paiements : échéances, nouveaux essais, changement de carte,
// résiliation.
//
// Ce que le module garantit :
//   - un paiement est noté en base avant d'être demandé, et passe par un seul
//     checkout, encaissable une seule fois ;
//   - son état est toujours relu chez SumUp : ni le navigateur, ni le webhook, ni
//     la réponse au débit ne sont crus ;
//   - tant que l'issue d'un paiement est inconnue, aucun autre ne part ;
//   - une panne ou une clé invalide n'est jamais comptée comme un refus de carte ;
//   - un paiement et ses effets dans l'app (Hooks.Paid) vont dans une seule
//     transaction, appliquée une seule fois.
//
// Prix, factures, e-mails et droits restent à l'app.
package subscription

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Glingling/subscriptions-sumup"
)

var (
	ErrDisabled          = errors.New("paiement non configuré")
	ErrAlreadySubscribed = errors.New("abonnement déjà en cours")
	ErrNoSubscription    = errors.New("aucun abonnement en cours")
	ErrNoCard            = errors.New("aucune carte enregistrée")
	ErrUnknownPayment    = errors.New("paiement inconnu")
	// ErrInProgress : un paiement attend encore son issue.
	ErrInProgress = errors.New("un paiement est déjà en cours")
	// ErrRefused : la carte est refusée, rien n'est payé.
	ErrRefused = errors.New("paiement refusé")
	// ErrCardNotSaved : le formulaire est rempli mais SumUp n'a gardé aucune carte.
	ErrCardNotSaved = errors.New("carte non enregistrée par SumUp")
	ErrBusy         = errors.New("facturation occupée, réessayer")
)

// Offer est ce qu'on vend : un montant par période, en mois ou en jours.
type Offer struct {
	Plan        string
	Description string // libellé du paiement chez SumUp
	AmountCents int64
	Months      int
	Days        int
}

func (o Offer) check() error {
	if o.AmountCents < 0 || o.Months < 0 || o.Days < 0 || (o.Months == 0) == (o.Days == 0) {
		return errors.New("subscription: offre invalide, une période en mois ou en jours est requise")
	}
	return nil
}

// Quote est un montant à payer. Meta est rendu tel quel à Hooks.Paid.
type Quote struct {
	AmountCents int64
	Description string
	Meta        string
}

// Hooks relie le module à l'app. Tous sont facultatifs.
type Hooks struct {
	// Quote donne le montant d'une échéance ; à défaut, celui de l'offre.
	// Il peut modifier sub (offre changée pour la période suivante).
	Quote func(ctx context.Context, sub *Subscription) (Quote, error)
	// Paid applique un paiement réussi (facture, crédits, accès) dans la
	// transaction qui le marque payé : une erreur annule tout, et le paiement
	// sera appliqué plus tard. N'utiliser que tx, et ne rien envoyer d'ici.
	// sub porte déjà la nouvelle période ; ce qu'on y change est enregistré.
	Paid func(tx *gorm.DB, sub *Subscription, p *Payment) error
	// Event prévient l'app après l'enregistrement : e-mails, cache. Il peut
	// manquer si le serveur s'arrête juste avant.
	Event func(ctx context.Context, e Event)
}

type EventKind string

const (
	EventPaid     EventKind = "paid"
	EventRefused  EventKind = "refused"  // échéance refusée ; Sub.NextChargeAt : prochain essai
	EventEnded    EventKind = "ended"    // abonnement terminé
	EventCard     EventKind = "card"     // carte enregistrée ou changée
	EventCanceled EventKind = "canceled" // résilié pour la fin de la période
	EventResumed  EventKind = "resumed"
)

type Event struct {
	Kind    EventKind
	Sub     Subscription
	Payment *Payment
	// Unpaid : terminé faute de paiement, et non par une résiliation.
	Unpaid bool
	// FirstCharge : le premier débit est refusé, l'abonnement n'a jamais démarré.
	FirstCharge bool
}

type Config struct {
	// App préfixe les identifiants de clients chez SumUp : le même compte
	// marchand peut servir à plusieurs projets.
	App         string
	ReturnURL   string // webhook, en https ; vide en local
	RedirectURL string // retour du client après sa banque ou la page hébergée
	Hosted      bool   // page de paiement de SumUp plutôt que le widget
	Currency    string // vide : EUR
	// CardCheckCents : montant demandé pour enregistrer une carte, rendu aussitôt
	// par SumUp. 0 convient en Europe ; ce n'est jamais un paiement.
	CardCheckCents int64
	// Retries : attente après chaque refus d'échéance ; le refus suivant met fin
	// à l'abonnement. nil : 1, 3 puis 5 jours.
	Retries []time.Duration
	// Continuity : payée dans ce délai après l'échéance, la nouvelle période suit
	// la précédente ; au-delà, elle commence au paiement. 0 : 24 h.
	Continuity time.Duration
	Hooks      Hooks
	Logger     *slog.Logger
	Now        func() time.Time // tests
	// CustomerID donne l'identifiant d'un client chez SumUp, à renseigner pour
	// garder celui de clients déjà enregistrés. À défaut : App-owner.
	CustomerID func(owner string) string
}

const (
	formTTL      = time.Hour        // validité d'un formulaire
	payerTTL     = 40 * time.Minute // le client a quitté la page de sa banque
	chargeTTL    = 24 * time.Hour   // sans réponse de la banque, le débit est fermé
	recheckAfter = 10 * time.Minute
	lockTTL      = 3 * time.Minute
	opTimeout    = 150 * time.Second // toujours moins que lockTTL
)

type Engine struct {
	db  *gorm.DB
	api *sumup.Client
	cfg Config
	log *slog.Logger
}

// New prépare le moteur. Les tables doivent exister (Migrate).
func New(db *gorm.DB, api *sumup.Client, cfg Config) (*Engine, error) {
	if db == nil || cfg.App == "" {
		return nil, errors.New("subscription: base et Config.App requis")
	}
	if cfg.Currency == "" {
		cfg.Currency = "EUR"
	}
	if cfg.Retries == nil {
		cfg.Retries = []time.Duration{24 * time.Hour, 3 * 24 * time.Hour, 5 * 24 * time.Hour}
	}
	if cfg.Continuity == 0 {
		cfg.Continuity = 24 * time.Hour
	}
	if cfg.CustomerID == nil {
		app := cfg.App
		cfg.CustomerID = func(owner string) string { return app + "-" + owner }
	}
	if !strings.HasPrefix(cfg.ReturnURL, "https://") {
		cfg.ReturnURL = "" // SumUp ne peut pas nous joindre : Tick suffit
	}
	l := cfg.Logger
	if l == nil {
		l = slog.Default()
	}
	// Une session neuve : aucune condition héritée de l'appelant.
	return &Engine{db: db.Session(&gorm.Session{NewDB: true}), api: api, cfg: cfg, log: l}, nil
}

// Enabled dit si SumUp est configuré.
func (e *Engine) Enabled() bool { return e != nil && e.api.Configured() }

// now est en UTC et à la seconde : SQLite compare les dates comme du texte.
func (e *Engine) now() time.Time {
	t := time.Now()
	if e.cfg.Now != nil {
		t = e.cfg.Now()
	}
	return t.UTC().Truncate(time.Second)
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (e *Engine) emit(ctx context.Context, ev Event) {
	if e.cfg.Hooks.Event != nil {
		e.cfg.Hooks.Event(ctx, ev)
	}
}

// Get rend l'abonnement d'un propriétaire ; Status vaut None s'il n'y en a pas.
func (e *Engine) Get(ctx context.Context, owner string) (*Subscription, error) {
	var s Subscription
	// Find plutôt que Take : GORM journalise une ligne absente comme une erreur.
	res := e.db.WithContext(ctx).Where("owner = ?", owner).Limit(1).Find(&s)
	if res.Error == nil && res.RowsAffected == 0 {
		return &Subscription{Owner: owner, Customer: e.cfg.CustomerID(owner), Status: None}, nil
	}
	return &s, res.Error
}

// Payments rend les paiements d'un propriétaire, du plus récent au plus ancien.
func (e *Engine) Payments(ctx context.Context, owner string) ([]Payment, error) {
	var out []Payment
	return out, e.db.WithContext(ctx).Where("owner = ?", owner).Order("created_at DESC, id").Find(&out).Error
}

// PaymentByCheckout retrouve un paiement par l'identifiant de son checkout, celui
// que connaît le navigateur. ErrUnknownPayment s'il n'est pas à ce propriétaire.
func (e *Engine) PaymentByCheckout(ctx context.Context, owner, checkoutID string) (*Payment, error) {
	if owner == "" || checkoutID == "" {
		return nil, ErrUnknownPayment
	}
	p, err := e.payment(ctx, "checkout_id = ? AND owner = ?", checkoutID, owner)
	if err == nil && p == nil {
		err = ErrUnknownPayment
	}
	return p, err
}

// payment rend nil si aucun paiement ne correspond.
func (e *Engine) payment(ctx context.Context, where string, args ...any) (*Payment, error) {
	var p Payment
	res := e.db.WithContext(ctx).Where(where, args...).Order("created_at, id").Limit(1).Find(&p)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	return &p, nil
}

// locked fait passer une seule opération à la fois sur un propriétaire, y compris
// entre plusieurs processus. Une opération commencée va à son terme même si la
// requête HTTP est abandonnée. wait : attendre son tour, sinon ErrBusy aussitôt.
func (e *Engine) locked(ctx context.Context, owner string, wait bool, f func(context.Context, *Subscription) error) error {
	if owner == "" || len(owner) > 64 {
		return errors.New("subscription: propriétaire invalide")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
	defer cancel()
	db := e.db.WithContext(ctx)
	customer := e.cfg.CustomerID(owner)
	if !sumup.ValidID(customer) {
		return fmt.Errorf("subscription: identifiant de client %q refusé", customer)
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&Subscription{Owner: owner, Customer: customer, Status: None}).Error; err != nil {
		return err
	}
	id := newID()
	for deadline := time.Now().Add(45 * time.Second); ; {
		// L'horloge réelle, pas celle des tests : un verrou protège d'un arrêt brutal.
		now := time.Now().UTC().Truncate(time.Second)
		res := db.Model(&Subscription{}).Where("owner = ? AND (lock_id = '' OR lock_until < ?)", owner, now).
			UpdateColumns(map[string]any{"lock_id": id, "lock_until": now.Add(lockTTL)})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 1 {
			break
		}
		if !wait || time.Now().After(deadline) {
			return ErrBusy
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := e.db.WithContext(c).Model(&Subscription{}).Where("owner = ? AND lock_id = ?", owner, id).
			UpdateColumns(map[string]any{"lock_id": "", "lock_until": nil}).Error; err != nil {
			e.log.Error("abonnement : verrou non rendu", "owner", owner, "err", err)
		}
	}()
	sub, err := e.Get(ctx, owner)
	if err != nil {
		return err
	}
	return f(ctx, sub)
}

// save enregistre l'abonnement, sauf son verrou.
func save(tx *gorm.DB, s *Subscription) error {
	return tx.Model(&Subscription{}).Where("owner = ?", s.Owner).Select("*").
		Omit("Owner", "LockID", "LockUntil", "CreatedAt").Updates(s).Error
}

// nextPeriod avance d'une période en gardant le jour d'origine : 31 janvier,
// 28 février, 31 mars.
func (s *Subscription) nextPeriod(from time.Time) time.Time {
	if s.Days > 0 {
		return from.AddDate(0, 0, s.Days)
	}
	y, m, _ := from.Date()
	last := time.Date(y, m+time.Month(s.Months)+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return time.Date(y, m+time.Month(s.Months), min(max(s.Anchor, 1), last),
		from.Hour(), from.Minute(), from.Second(), 0, time.UTC)
}
