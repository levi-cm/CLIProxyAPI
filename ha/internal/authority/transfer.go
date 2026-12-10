package authority

import (
	"context"
	"errors"

	clientv3 "go.etcd.io/etcd/client/v3"
)

var ErrConflict = errors.New("handover compare failed")

type TransferView struct {
	Attempt     Key[Attempt]
	Acquired    Key[Acquired]
	Incarnation int64
}

func (s *Store) Transfer(ctx context.Context) (TransferView, error) {
	kvs, err := s.read(ctx, handoverKey, acquiredKey, authorityKey)
	if err != nil {
		return TransferView{}, err
	}
	attempt, err := decode[Attempt](kvs[0])
	if err != nil {
		return TransferView{}, err
	}
	acquired, err := decode[Acquired](kvs[1])
	if err != nil {
		return TransferView{}, err
	}
	view := TransferView{Attempt: attempt, Acquired: acquired}
	if kvs[2] != nil {
		view.Incarnation = kvs[2].ModRevision
	}
	return view, nil
}

func (s *Store) Prepare(ctx context.Context, attempt Attempt) (Key[Attempt], error) {
	if attempt.From != s.cfg.Node || !validTarget(attempt.From, attempt.To) ||
		attempt.FromIncarnation <= 0 || attempt.ID == "" {
		return Key[Attempt]{}, errors.New("invalid preparation")
	}
	view, err := s.Transfer(ctx)
	if err != nil {
		return Key[Attempt]{}, err
	}
	if view.Incarnation != attempt.FromIncarnation ||
		(view.Attempt.Mod != 0 && (view.Attempt.Value.Mode != "normal" || view.Attempt.Value.State != "cancelled")) {
		return Key[Attempt]{}, ErrConflict
	}
	attempt.State, attempt.Mode = "prepared", "normal"
	return s.changeAttempt(ctx, attempt, []clientv3.Cmp{
		s.cmpIncarnation(attempt.FromIncarnation), s.cmpMod(handoverKey, view.Attempt.Mod),
	})
}

func (s *Store) Commit(ctx context.Context, prepared Key[Attempt]) (Key[Attempt], error) {
	if !s.ownAttempt(prepared, "prepared") {
		return Key[Attempt]{}, ErrConflict
	}
	attempt := prepared.Value
	attempt.State = "committed"
	// The source commits only after its proxy confirmed the fence, so the
	// commit also releases the incarnation. If the target never acquires
	// and the attempt is cancelled, either node may then acquire at once.
	return s.changeAttempt(ctx, attempt, []clientv3.Cmp{
		s.cmpIncarnation(attempt.FromIncarnation), s.cmpMod(handoverKey, prepared.Mod),
	}, clientv3.OpDelete(s.key(authorityKey)),
		clientv3.OpPut(s.key(releasedKey), jsonValue(Release{Node: s.cfg.Node, Released: attempt.FromIncarnation})))
}

func (s *Store) CancelPrepared(ctx context.Context, prepared Key[Attempt]) (Key[Attempt], error) {
	if !s.ownAttempt(prepared, "prepared") {
		return Key[Attempt]{}, ErrConflict
	}
	attempt := prepared.Value
	attempt.State = "cancelled"
	return s.changeAttempt(ctx, attempt, []clientv3.Cmp{
		s.cmpMod(handoverKey, prepared.Mod),
	})
}

func (s *Store) CancelCommitted(ctx context.Context, committed Key[Attempt]) (Key[Attempt], error) {
	if !s.ownAttempt(committed, "committed") {
		return Key[Attempt]{}, ErrConflict
	}
	attempt := committed.Value
	attempt.State = "cancelled"
	return s.changeAttempt(ctx, attempt, []clientv3.Cmp{
		s.cmpIncarnation(0), s.cmpMod(handoverKey, committed.Mod), s.cmpMod(acquiredKey, attempt.FromIncarnation),
	})
}

func (s *Store) ownAttempt(key Key[Attempt], state string) bool {
	a := key.Value
	return key.Mod > 0 && a.State == state && a.Mode == "normal" && a.ID != "" &&
		a.From == s.cfg.Node && validTarget(a.From, a.To) && a.FromIncarnation > 0
}

func (s *Store) changeAttempt(ctx context.Context, attempt Attempt, compares []clientv3.Cmp, extra ...clientv3.Op) (Key[Attempt], error) {
	writes := append([]clientv3.Op{clientv3.OpPut(s.key(handoverKey), jsonValue(attempt))}, extra...)
	rev, err := s.txn(ctx, compares, writes...)
	if err != nil {
		return Key[Attempt]{}, err
	}
	if rev == 0 {
		return Key[Attempt]{}, ErrConflict
	}
	return Key[Attempt]{Value: attempt, Mod: rev}, nil
}
