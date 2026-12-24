package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Glingling/subscriptions-sumup"
)

// Form est un formulaire SumUp à montrer au client : CheckoutID pour le widget,
// URL pour la page hébergée.
type Form struct {
	PaymentID  string
	CheckoutID string
	URL        string
}

// Subscribe ouvre l'enregistrement d'une carte ; une fois rempli, l'abonnement
// démarre et la première période est débitée. email peut être vide.
func (e *Engine) Subscribe(ctx context.Context, owner, email string, offer Offer) (*Form, error) {
	if err := offer.check(); err != nil {
		return nil, err
	}
	return e.openForm(ctx, owner, email, &Payment{Kind: KindCard, Description: offer.Description, Offer: &offer},
		func(s *Subscription) error {
			if s.Live() {
				return ErrAlreadySubscribed
			}
			return nil
		})
}

// ChangeCard ouvre l'enregistrement d'une autre carte. Un retard est repris
// aussitôt avec elle.
func (e *Engine) ChangeCard(ctx context.Context, owner, email string) (*Form, error) {
	return e.openForm(ctx, owner, email, &Payment{Kind: KindCard, Description: "Changement de carte"},
		func(s *Subscription) error {
			if !s.Live() {
				return ErrNoSubscription
			}
			return nil
		})
}

// OpenPayment ouvre un paiement ponctuel (crédits, don…) que le client fait dans
// le formulaire, sans abonnement ni carte gardée.
func (e *Engine) OpenPayment(ctx context.Context, owner string, q Quote) (*Form, error) {
	if q.AmountCents <= 0 {
		return nil, errors.New("subscription: montant invalide")
	}
	return e.openForm(ctx, owner, "", &Payment{Kind: KindForm, AmountCents: q.AmountCents, Description: q.Description, Meta: q.Meta}, nil)
}

func (e *Engine) openForm(ctx context.Context, owner, email string, p *Payment, check func(*Subscription) error) (*Form, error) {
	if !e.Enabled() {
		return nil, ErrDisabled
	}
	var form *Form
	err := e.locked(ctx, owner, true, func(ctx context.Context, sub *Subscription) error {
		if check != nil {
			if err := check(sub); err != nil {
				return err
			}
		}
		if p.Kind == KindCard {
			p.AmountCents = e.cfg.CardCheckCents
		}
		if err := e.addPayment(ctx, sub, p); err != nil {
			return err
		}
		n := e.checkout(sub, p)
		n.Hosted, n.ValidUntil = e.cfg.Hosted, p.CreatedAt.Add(formTTL)
		if p.Kind == KindCard {
			if err := e.api.EnsureCustomer(ctx, sub.Customer, email); err != nil {
				return errors.Join(err, e.closePayment(ctx, p, Failed))
			}
			n.Setup, n.Customer = true, sub.Customer
		} else {
			n.Customer = ""
		}
		co, err := e.api.CreateCheckout(ctx, n)
		if err != nil {
			// Le client n'a jamais reçu ce formulaire : il ne sera pas payé.
			return errors.Join(err, e.closePayment(ctx, p, Failed))
		}
		form = &Form{PaymentID: p.ID, CheckoutID: co.ID, URL: co.HostedURL}
		return e.setCheckout(ctx, p, co.ID)
	})
	if err != nil {
		return nil, err
	}
	return form, nil
}

// Charge débite la carte enregistrée d'un montant ponctuel : complément de prix,
// option. present : le client est devant l'écran ; sa banque peut alors demander
// une confirmation, à suivre avec NextStep, le paiement restant Pending.
// ErrRefused : rien n'est payé, l'abonnement ne change pas. ErrInProgress :
// l'issue n'est pas encore connue, Hooks.Paid sera appelé si l'argent arrive.
func (e *Engine) Charge(ctx context.Context, owner string, q Quote, present bool) (*Payment, *sumup.NextStep, error) {
	if !e.Enabled() {
		return nil, nil, ErrDisabled
	}
	if q.AmountCents < 0 {
		return nil, nil, errors.New("subscription: montant invalide")
	}
	p := &Payment{Kind: KindCharge, AmountCents: q.AmountCents, Description: q.Description, Meta: q.Meta, Present: present}
	var next *sumup.NextStep
	err := e.locked(ctx, owner, true, func(ctx context.Context, sub *Subscription) error {
		if sub.CardToken == "" {
			return ErrNoCard
		}
		if open, err := e.openCharge(ctx, owner); err != nil || open != nil {
			return errors.Join(err, ErrInProgress)
		}
		if err := e.addPayment(ctx, sub, p); err != nil {
			return err
		}
		var err error
		next, err = e.settle(ctx, sub, p)
		switch {
		case err != nil:
			e.log.Warn("abonnement : issue inconnue", "owner", owner, "payment", p.ID, "err", err)
			return ErrInProgress
		case p.Status == Failed:
			return ErrRefused
		case p.Status == Pending && next == nil:
			return ErrInProgress
		}
		return nil
	})
	return p, next, err
}

// SetOffer change l'offre pour la prochaine échéance, sans rien débiter.
func (e *Engine) SetOffer(ctx context.Context, owner string, offer Offer) error {
	if err := offer.check(); err != nil {
		return err
	}
	return e.locked(ctx, owner, true, func(ctx context.Context, sub *Subscription) error {
		if !sub.Live() {
			return ErrNoSubscription
		}
		sub.setOffer(offer)
		return save(e.db.WithContext(ctx), sub)
	})
}

func (s *Subscription) setOffer(o Offer) {
	s.Plan, s.Description, s.AmountCents, s.Months, s.Days = o.Plan, o.Description, o.AmountCents, o.Months, o.Days
}

// Cancel arrête l'abonnement à la fin de la période payée.
func (e *Engine) Cancel(ctx context.Context, owner string) error {
	return e.locked(ctx, owner, true, func(ctx context.Context, sub *Subscription) error {
		if !sub.Live() {
			return ErrNoSubscription
		}
		if sub.CancelAtEnd {
			return nil
		}
		sub.CancelAtEnd = true
		if err := save(e.db.WithContext(ctx), sub); err != nil {
			return err
		}
		e.emit(ctx, Event{Kind: EventCanceled, Sub: *sub})
		if err := e.advance(ctx, sub, true); err != nil {
			// La résiliation est enregistrée ; Tick la terminera.
			e.log.Warn("abonnement : résiliation à terminer", "owner", owner, "err", err)
		}
		return nil
	})
}

// Resume annule une résiliation tant que la période payée court.
func (e *Engine) Resume(ctx context.Context, owner string) error {
	return e.locked(ctx, owner, true, func(ctx context.Context, sub *Subscription) error {
		if !sub.Live() || (sub.CancelAtEnd && !sub.Open(e.now(), 0)) {
			return ErrNoSubscription
		}
		if !sub.CancelAtEnd {
			return nil
		}
		sub.CancelAtEnd = false
		if err := save(e.db.WithContext(ctx), sub); err != nil {
			return err
		}
		e.emit(ctx, Event{Kind: EventResumed, Sub: *sub})
		return nil
	})
}

// Close termine tout de suite, avant la suppression d'un compte : formulaires et
// débits fermés chez SumUp, carte oubliée. ErrInProgress : la banque n'a pas
// encore répondu, réessayer plus tard. Les lignes restent en base.
func (e *Engine) Close(ctx context.Context, owner string) error {
	return e.locked(ctx, owner, true, func(ctx context.Context, sub *Subscription) error {
		var open []Payment
		if err := e.db.WithContext(ctx).Where("owner = ? AND status = ?", owner, Pending).Find(&open).Error; err != nil {
			return err
		}
		sub.CancelAtEnd = true
		for i := range open {
			if err := e.abandon(ctx, sub, &open[i]); err != nil {
				return err
			}
			if open[i].Status == Pending {
				return ErrInProgress
			}
		}
		if !sub.Live() && sub.CardToken == "" {
			return nil
		}
		return e.end(ctx, sub, false)
	})
}

// Confirm relit un paiement chez SumUp, au retour du client. Pour un abonnement,
// Paid veut dire que la carte est gardée et la première période payée. S'il reste
// Pending alors que le Payment relu est Paid, la carte est gardée et le premier
// débit attend la banque. Après ChangeCard, seule la carte est concernée : l'état
// d'un éventuel retard se lit avec Get. ErrCardNotSaved est définitif : ce paiement
// est clos, une carte gardée en retard par SumUp n'est ni utilisée ni débitée.
func (e *Engine) Confirm(ctx context.Context, owner, paymentID string) (string, error) {
	p, err := e.payment(ctx, "id = ? AND owner = ?", paymentID, owner)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", ErrUnknownPayment
	}
	return e.sync(ctx, p, true, true)
}

// Notified relit le checkout annoncé par le webhook. Un checkout qui n'est pas à
// nous est ignoré.
func (e *Engine) Notified(ctx context.Context, checkoutID string) error {
	if !e.Enabled() || !sumup.ValidID(checkoutID) {
		return nil
	}
	p, err := e.payment(ctx, "checkout_id = ?", checkoutID)
	if err != nil || p == nil {
		return err
	}
	_, err = e.sync(ctx, p, true, false)
	return err
}

// Webhook reçoit les notifications de SumUp. Elles ne sont pas signées : seul
// l'identifiant est lu, l'état vient toujours de l'API. Une erreur (500) fait
// revenir SumUp plus tard.
func (e *Engine) Webhook() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&n) != nil || !sumup.ValidID(n.ID) {
			http.Error(w, "notification illisible", http.StatusBadRequest)
			return
		}
		if err := e.Notified(r.Context(), n.ID); err != nil {
			e.log.Warn("abonnement : webhook", "checkout", n.ID, "err", err)
			http.Error(w, "à renvoyer", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// Run appelle Tick à intervalle régulier, jusqu'à l'arrêt.
func (e *Engine) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := e.Tick(ctx); err != nil && ctx.Err() == nil {
			e.log.Error("abonnement : passe", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick débite les échéances, reprend les paiements sans nouvelles et termine les
// résiliations. Plusieurs processus peuvent l'appeler en même temps.
func (e *Engine) Tick(ctx context.Context) error {
	if !e.Enabled() {
		return nil
	}
	now := e.now()
	var forms []Payment
	errs := []error{e.db.WithContext(ctx).
		Where("status = ? AND kind IN ? AND created_at < ?", Pending, []string{KindCard, KindForm}, now.Add(-2*time.Minute)).
		Where("next_check_at IS NULL OR next_check_at <= ?", now).
		Order("created_at").Find(&forms).Error}
	for i := range forms {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := e.sync(ctx, &forms[i], false, false); err != nil && !errors.Is(err, ErrBusy) {
			errs = append(errs, err)
		}
	}
	var owners []string
	charges := e.db.Model(&Payment{}).Select("owner").Where("status = ? AND kind IN ?", Pending, []string{KindRenewal, KindCharge})
	errs = append(errs, e.db.WithContext(ctx).Model(&Subscription{}).
		Where(e.db.Where("owner IN (?)", charges).
			Or("status IN ? AND NOT cancel_at_end AND next_charge_at <= ?", []string{Starting, Active, PastDue}, now).
			Or("status IN ? AND cancel_at_end AND (status <> ? OR period_end <= ?)", []string{Starting, Active, PastDue}, Active, now)).
		Order("next_charge_at").Pluck("owner", &owners).Error)
	for _, o := range owners {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := e.locked(ctx, o, false, func(ctx context.Context, sub *Subscription) error { return e.advance(ctx, sub, false) })
		if err != nil && !errors.Is(err, ErrBusy) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
