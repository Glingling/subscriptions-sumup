package subscription

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/Glingling/subscriptions-sumup"
)

func (e *Engine) addPayment(ctx context.Context, sub *Subscription, p *Payment) error {
	p.ID, p.Owner, p.Status, p.Currency = newID(), sub.Owner, Pending, e.cfg.Currency
	p.CreatedAt = e.now()
	return e.db.WithContext(ctx).Create(p).Error
}

func (e *Engine) setCheckout(ctx context.Context, p *Payment, id string) error {
	p.CheckoutID = id
	return e.db.WithContext(ctx).Model(&Payment{}).Where("id = ?", p.ID).Update("checkout_id", id).Error
}

// closePayment note qu'un paiement n'aura pas lieu.
func (e *Engine) closePayment(ctx context.Context, p *Payment, status string) error {
	p.Status = status
	return e.db.WithContext(ctx).Model(&Payment{}).Where("id = ? AND status = ?", p.ID, Pending).Update("status", status).Error
}

func (e *Engine) checkout(sub *Subscription, p *Payment) sumup.NewCheckout {
	return sumup.NewCheckout{Reference: p.ID, Cents: p.AmountCents, Currency: p.Currency, Description: p.Description,
		Customer: sub.Customer, ReturnURL: e.cfg.ReturnURL, RedirectURL: e.cfg.RedirectURL}
}

// openCharge rend le débit dont l'issue est encore inconnue, ou nil.
func (e *Engine) openCharge(ctx context.Context, owner string) (*Payment, error) {
	return e.payment(ctx, "owner = ? AND status = ? AND kind IN ?", owner, Pending, []string{KindRenewal, KindCharge})
}

// paid vérifie qu'un checkout payé est bien celui qu'on a demandé.
func paid(p *Payment, co *sumup.Checkout) (bool, error) {
	if co.Status != sumup.Paid {
		return false, nil
	}
	if co.Reference != p.ID || !strings.EqualFold(co.Currency, p.Currency) || co.Cents() != p.AmountCents {
		return false, fmt.Errorf("ALERTE : le checkout payé %s (%d %s) ne correspond pas au paiement %s", co.ID, co.Cents(), co.Currency, p.ID)
	}
	return true, nil
}

// closeCheckout ferme un checkout et le relit : il a pu être payé juste avant.
func (e *Engine) closeCheckout(ctx context.Context, id string) (*sumup.Checkout, error) {
	if err := e.api.Close(ctx, id); err != nil {
		return nil, err
	}
	co, err := e.api.Checkout(ctx, id)
	if sumup.NotFound(err) {
		return &sumup.Checkout{ID: id, Status: sumup.Expired}, nil
	}
	if err == nil && co.Status == sumup.Pending {
		err = fmt.Errorf("checkout %s encore ouvert après sa fermeture", id)
	}
	return co, err
}

// ------------------------------------------------------------------ formulaires

// sync aligne un paiement sur son état chez SumUp et en applique les effets.
// answered : le résultat est rendu au client, une carte non gardée l'est alors
// pour de bon. Sinon (webhook, passe), SumUp a peut-être juste du retard.
func (e *Engine) sync(ctx context.Context, p *Payment, wait, answered bool) (string, error) {
	if !e.Enabled() {
		return "", ErrDisabled
	}
	status := ""
	err := e.locked(ctx, p.Owner, wait, func(ctx context.Context, sub *Subscription) error {
		var err error
		if p, err = e.payment(ctx, "id = ?", p.ID); err != nil || p == nil {
			return err
		}
		if p.Kind == KindRenewal || p.Kind == KindCharge {
			if p.Status == Pending {
				_, err = e.settle(ctx, sub, p)
			}
			status = p.Status
			return err
		}
		if p.Status == Pending {
			if err := e.readForm(ctx, sub, p); err != nil {
				if answered && errors.Is(err, ErrCardNotSaved) {
					return errors.Join(err, e.closePayment(ctx, p, Failed))
				}
				return errors.Join(err, e.recheckLater(ctx, p))
			}
		}
		status = p.Status
		if p.Kind != KindCard || p.Status != Paid || (p.Offer == nil && sub.Status != PastDue) {
			return nil
		}
		// Carte gardée : la première période, ou le retard, est débité tout de suite.
		if err := e.advance(ctx, sub, true); err != nil {
			e.log.Warn("abonnement : premier débit à reprendre", "owner", sub.Owner, "err", err)
		}
		if p.Offer == nil { // la carte est changée, quoi que donne le débit
			return nil
		}
		switch sub.Status {
		case Active:
		case Starting:
			status = Pending
		default:
			status = Failed
		}
		return nil
	})
	return status, err
}

func (e *Engine) readForm(ctx context.Context, sub *Subscription, p *Payment) error {
	late := e.now().Sub(p.CreatedAt) > formTTL
	if p.CheckoutID == "" { // arrêt avant de le noter : le client ne l'a jamais reçu
		if late {
			return e.closePayment(ctx, p, Expired)
		}
		return nil
	}
	co, err := e.api.Checkout(ctx, p.CheckoutID)
	if sumup.NotFound(err) && late {
		return e.closePayment(ctx, p, Expired)
	}
	if err != nil {
		return err
	}
	// Un refus laisse le client réessayer tant que le formulaire est valide.
	if co.Status != sumup.Paid && !co.Processing() && (late || co.Status == sumup.Expired) {
		if co, err = e.closeCheckout(ctx, p.CheckoutID); err != nil {
			return err
		}
		if co.Status != sumup.Paid {
			return e.closePayment(ctx, p, Expired)
		}
	}
	ok, err := paid(p, co)
	if err != nil || !ok {
		return err
	}
	if p.Kind == KindCard {
		err := e.cardSaved(ctx, sub, p, co)
		if late && errors.Is(err, ErrCardNotSaved) {
			e.log.Warn("abonnement : formulaire abandonné", "owner", sub.Owner, "err", err)
			return e.closePayment(ctx, p, Failed)
		}
		return err
	}
	return e.apply(ctx, sub, p, co, nil)
}

// cardSaved garde la carte, et prépare l'abonnement demandé avec elle.
func (e *Engine) cardSaved(ctx context.Context, sub *Subscription, p *Payment, co *sumup.Checkout) error {
	cards, err := e.api.Cards(ctx, sub.Customer)
	if err != nil {
		return err
	}
	var card sumup.Card
	for _, c := range cards {
		if co.Instrument.Token != "" {
			if c.Token == co.Instrument.Token {
				card = c
			}
		} else if c.Active && c.Token != sub.CardToken && c.Created >= card.Created { // à défaut, la plus récente
			card = c
		}
	}
	if card.Token == "" {
		card.Token = co.Instrument.Token
	}
	if !sumup.ValidID(card.Token) {
		return fmt.Errorf("paiement %s : %w", p.ID, ErrCardNotSaved)
	}
	old := sub.CardToken
	err = e.apply(ctx, sub, p, co, func() {
		sub.CardToken, sub.CardLast4, sub.CardType = card.Token, card.Last4, card.Type
		now := e.now()
		if p.Offer != nil && !sub.Live() {
			sub.setOffer(*p.Offer)
			sub.Status, sub.Attempts, sub.CancelAtEnd, sub.NextChargeAt = Starting, 0, false, &now
		} else if sub.Status == PastDue {
			// Un essai de plus, tout de suite. Refusé, il ne change pas la suite prévue :
			// enchaîner les cartes ne repousse pas la fin.
			if sub.NextChargeAt != nil && sub.NextChargeAt.After(now) {
				sub.PlannedChargeAt = sub.NextChargeAt
			}
			sub.NextChargeAt = &now
		}
	})
	if err != nil {
		return err
	}
	if old != "" && old != card.Token {
		e.forget(ctx, sub.Customer, old)
	}
	return nil
}

func (e *Engine) forget(ctx context.Context, customer, token string) {
	if err := e.api.ForgetCard(ctx, customer, token); err != nil {
		e.log.Warn("abonnement : carte non effacée chez SumUp", "customer", customer, "err", err)
	}
}

// ---------------------------------------------------------------------- débits

func (e *Engine) recheckLater(ctx context.Context, p *Payment) error {
	t := e.now().Add(recheckAfter)
	p.NextCheckAt = &t
	return e.db.WithContext(ctx).Model(&Payment{}).Where("id = ?", p.ID).Update("next_check_at", t).Error
}

// advance fait avancer un abonnement : débit sans issue connue, résiliation,
// échéance. force : sans attendre le délai de relecture. Avec le verrou.
func (e *Engine) advance(ctx context.Context, sub *Subscription, force bool) error {
	open, err := e.openCharge(ctx, sub.Owner)
	if err != nil {
		return err
	}
	now := e.now()
	if open != nil {
		if !force && open.NextCheckAt != nil && open.NextCheckAt.After(now) {
			return nil
		}
		_, err := e.settle(ctx, sub, open)
		if err != nil || open.Status == Pending || !sub.CancelAtEnd {
			return err
		}
	}
	if !sub.Live() {
		return nil
	}
	if sub.CancelAtEnd {
		if sub.Status != Active || !sub.Open(now, 0) {
			return e.end(ctx, sub, false)
		}
		return nil
	}
	if sub.NextChargeAt == nil || sub.NextChargeAt.After(now) {
		return nil
	}
	if sub.CardToken == "" {
		return e.refused(ctx, sub, nil)
	}
	q := Quote{AmountCents: sub.AmountCents, Description: sub.Description}
	if e.cfg.Hooks.Quote != nil {
		if q, err = e.cfg.Hooks.Quote(ctx, sub); err != nil {
			return err
		}
		if q.AmountCents < 0 {
			return errors.New("subscription: montant d'échéance négatif")
		}
		if err := save(e.db.WithContext(ctx), sub); err != nil {
			return err
		}
	}
	p := &Payment{Kind: KindRenewal, AmountCents: q.AmountCents, Description: q.Description, Meta: q.Meta}
	if err := e.addPayment(ctx, sub, p); err != nil {
		return err
	}
	_, err = e.settle(ctx, sub, p)
	return err
}

// settle mène un débit à son terme et l'applique. p.Status reste Pending tant que
// l'issue est inconnue ; le reprendre est sans danger, c'est le même checkout.
func (e *Engine) settle(ctx context.Context, sub *Subscription, p *Payment) (*sumup.NextStep, error) {
	co, next, err := e.collect(ctx, sub, p)
	ok := false
	if err == nil {
		ok, err = paid(p, co)
	}
	switch {
	case err != nil:
		return nil, errors.Join(err, e.recheckLater(ctx, p))
	case ok:
		if err := e.apply(ctx, sub, p, co, func() { e.renew(sub, p) }); err != nil {
			return nil, errors.Join(err, e.recheckLater(ctx, p))
		}
		return nil, nil
	case co.Status == sumup.Pending:
		return next, e.recheckLater(ctx, p)
	}
	return nil, e.refused(ctx, sub, p)
}

// collect débite et rend l'état du checkout, toujours relu. FAILED et EXPIRED
// veulent dire que ce checkout est fermé : il ne sera jamais encaissé.
func (e *Engine) collect(ctx context.Context, sub *Subscription, p *Payment) (*sumup.Checkout, *sumup.NextStep, error) {
	if p.AmountCents == 0 { // rien à payer : la période est offerte
		return &sumup.Checkout{Reference: p.ID, Currency: p.Currency, Status: sumup.Paid}, nil, nil
	}
	canceled := p.Kind == KindRenewal && sub.CancelAtEnd
	if p.CheckoutID == "" {
		if canceled { // le checkout est noté avant le débit : rien n'a été débité
			return &sumup.Checkout{Status: sumup.Expired}, nil, nil
		}
		co, err := e.api.CreateCheckout(ctx, e.checkout(sub, p))
		if sumup.Refused(err) { // rien n'est créé, rien ne sera débité
			e.log.Error("abonnement : SumUp refuse le paiement", "owner", sub.Owner, "payment", p.ID, "err", err)
			return &sumup.Checkout{Status: sumup.Expired}, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if err := e.setCheckout(ctx, p, co.ID); err != nil {
			return nil, nil, err
		}
	}
	co, err := e.api.Checkout(ctx, p.CheckoutID)
	if sumup.NotFound(err) && e.now().Sub(p.CreatedAt) > chargeTTL {
		e.log.Error("abonnement : checkout disparu chez SumUp", "owner", sub.Owner, "payment", p.ID, "checkout", p.CheckoutID)
		return &sumup.Checkout{ID: p.CheckoutID, Status: sumup.Expired}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	ttl, since := chargeTTL, p.CreatedAt
	if p.Present {
		ttl = payerTTL
	}
	if p.Kind == KindRenewal {
		// Seul le silence de la banque compte, pas une panne avant le débit.
		since = e.now()
		if p.SubmittedAt != nil {
			since = *p.SubmittedAt
		}
	}
	stop := canceled || sub.CardToken == "" || e.now().Sub(since) > ttl
	if co.Status == sumup.Pending && !co.Processing() && !stop {
		if p.Present && p.SubmittedAt != nil {
			return co, nil, nil // le client est chez sa banque
		}
		if p.Present {
			if err := e.submitted(ctx, p); err != nil {
				return nil, nil, err
			}
		}
		next, cerr := e.api.Charge(ctx, p.CheckoutID, sub.Customer, sub.CardToken, p.Present)
		if cerr != nil {
			e.log.Warn("abonnement : débit", "owner", sub.Owner, "payment", p.ID, "err", cerr)
		}
		if co, err = e.api.Checkout(ctx, p.CheckoutID); err != nil {
			return nil, nil, err
		}
		if next != nil && p.Present && co.Status == sumup.Pending {
			return co, next, nil
		}
		stop = next != nil || sumup.Refused(cerr)
		if co.Status == sumup.Pending && cerr != nil && !stop {
			return nil, nil, cerr // panne ou réglage : on reprendra
		}
	}
	if co.Status == sumup.Pending && !stop && p.SubmittedAt == nil {
		return co, nil, e.submitted(ctx, p) // la banque a un jour pour répondre
	}
	if co.Status == sumup.Paid || (co.Status == sumup.Pending && !stop) {
		return co, nil, nil
	}
	co, err = e.closeCheckout(ctx, p.CheckoutID)
	return co, nil, err
}

func (e *Engine) submitted(ctx context.Context, p *Payment) error {
	now := e.now()
	p.SubmittedAt = &now
	return e.db.WithContext(ctx).Model(&Payment{}).Where("id = ?", p.ID).Update("submitted_at", now).Error
}

// renew ouvre la période payée par une échéance.
func (e *Engine) renew(sub *Subscription, p *Payment) {
	if p.Kind != KindRenewal {
		return
	}
	now := e.now()
	start := now
	if sub.PeriodEnd != nil && sub.Status != Starting && now.Before(sub.PeriodEnd.Add(e.cfg.Continuity)) {
		start = sub.PeriodEnd.UTC()
	} else {
		sub.Anchor = start.Day()
	}
	if sub.Anchor == 0 {
		sub.Anchor = start.Day()
	}
	end := sub.nextPeriod(start)
	sub.PeriodStart, sub.PeriodEnd, sub.NextChargeAt = &start, &end, &end
	sub.Status, sub.Attempts, sub.PlannedChargeAt = Active, 0, nil
	p.PeriodStart, p.PeriodEnd = &start, &end
}

// apply marque un paiement payé et applique ses effets, une seule fois, dans une
// seule transaction. En cas d'échec, sub et p reprennent leur valeur.
func (e *Engine) apply(ctx context.Context, sub *Subscription, p *Payment, co *sumup.Checkout, change func()) error {
	oldSub, oldP := *sub, *p
	now := e.now()
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if change != nil {
			change()
		}
		p.Status, p.PaidAt, p.NextCheckAt = Paid, &now, nil
		p.TransactionID, p.TransactionCode = co.Successful()
		res := tx.Model(&Payment{}).Where("id = ? AND status = ?", p.ID, Pending).
			Select("Status", "PaidAt", "NextCheckAt", "TransactionID", "TransactionCode", "PeriodStart", "PeriodEnd").Updates(p)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("paiement %s déjà traité", p.ID)
		}
		if p.Kind != KindCard && e.cfg.Hooks.Paid != nil {
			if err := e.cfg.Hooks.Paid(tx, sub, p); err != nil {
				return err
			}
		}
		return save(tx, sub)
	})
	if err != nil {
		*sub, *p = oldSub, oldP
		return err
	}
	kind, paid := EventPaid, *p
	if p.Kind == KindCard {
		kind = EventCard
	}
	e.emit(ctx, Event{Kind: kind, Sub: *sub, Payment: &paid})
	return nil
}

// refused note un refus ; pour une échéance, prévoit l'essai suivant ou termine.
// p est nil quand il n'y avait aucune carte à débiter.
func (e *Engine) refused(ctx context.Context, sub *Subscription, p *Payment) error {
	if p != nil && p.Kind != KindRenewal {
		return e.closePayment(ctx, p, Failed)
	}
	// Terminé : premier débit refusé, résilié, ou essais épuisés.
	planned := sub.PlannedChargeAt
	sub.PlannedChargeAt = nil
	over := sub.Status == Starting || sub.CancelAtEnd || (planned == nil && sub.Attempts >= len(e.cfg.Retries))
	old := *sub
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if p != nil {
			if err := tx.Model(&Payment{}).Where("id = ? AND status = ?", p.ID, Pending).Update("status", Failed).Error; err != nil {
				return err
			}
		}
		if over || !sub.Live() {
			return nil
		}
		if planned != nil { // essai d'une nouvelle carte, en plus de ceux prévus
			sub.NextChargeAt = planned
			return save(tx, sub)
		}
		next := e.now().Add(e.cfg.Retries[sub.Attempts])
		sub.Status, sub.NextChargeAt = PastDue, &next
		sub.Attempts++
		return save(tx, sub)
	})
	if err != nil {
		*sub = old
		return err
	}
	if p != nil {
		p.Status = Failed
	}
	if !sub.Live() {
		return nil
	}
	if over {
		return e.end(ctx, sub, !sub.CancelAtEnd)
	}
	e.emit(ctx, Event{Kind: EventRefused, Sub: *sub, Payment: p})
	return nil
}

// end termine l'abonnement et oublie la carte.
func (e *Engine) end(ctx context.Context, sub *Subscription, unpaid bool) error {
	old, token := *sub, sub.CardToken
	sub.Status, sub.NextChargeAt, sub.PlannedChargeAt = Ended, nil, nil
	sub.CardToken, sub.CardLast4, sub.CardType = "", "", ""
	if err := save(e.db.WithContext(ctx), sub); err != nil {
		*sub = old
		return err
	}
	if token != "" {
		e.forget(ctx, sub.Customer, token)
	}
	e.emit(ctx, Event{Kind: EventEnded, Sub: *sub, Unpaid: unpaid, FirstCharge: unpaid && old.Status == Starting})
	return nil
}

// abandon ferme un paiement en cours, ou l'applique s'il vient d'être payé.
func (e *Engine) abandon(ctx context.Context, sub *Subscription, p *Payment) error {
	co := &sumup.Checkout{Status: sumup.Expired}
	if p.CheckoutID != "" {
		var err error
		if co, err = e.api.Checkout(ctx, p.CheckoutID); sumup.NotFound(err) {
			return e.closePayment(ctx, p, Expired)
		} else if err != nil {
			return err
		}
		if co.Processing() && co.Status == sumup.Pending {
			return nil
		}
		if co.Status != sumup.Paid {
			if co, err = e.closeCheckout(ctx, p.CheckoutID); err != nil {
				return err
			}
		}
	}
	ok, err := paid(p, co)
	switch {
	case err != nil:
		return err
	case !ok:
		return e.closePayment(ctx, p, Expired)
	case p.Kind == KindCard:
		// Carte enregistrée à l'instant : elle sera oubliée avec l'abonnement.
		if sub.CardToken != "" && sub.CardToken != co.Instrument.Token {
			e.forget(ctx, sub.Customer, sub.CardToken)
		}
		return e.apply(ctx, sub, p, co, func() { sub.CardToken = co.Instrument.Token })
	}
	return e.apply(ctx, sub, p, co, func() { e.renew(sub, p) })
}
