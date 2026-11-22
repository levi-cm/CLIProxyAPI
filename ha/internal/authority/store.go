package authority

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
)

const (
	authorityKey = "authority"
	handoverKey  = "handover"
	configKey    = "s2/config"
	acquiredKey  = "s2/acquired"
	seqKey       = "seq"
)

type Store struct {
	cfg       config.Config
	client    *clientv3.Client
	endpoints []*clientv3.Client
}

type Holder struct {
	Node       string    `json:"holder"`
	Seq        int64     `json:"seq"`
	AcquiredAt time.Time `json:"acquired_at"`
}

type Acquired struct {
	Node      string `json:"holder"`
	AttemptID string `json:"attempt_id"`
}

type Hashes struct {
	Active   string `json:"active"`
	Previous string `json:"previous"`
	Staged   string `json:"staged"`
}

type Attempt struct {
	ID              string `json:"attempt_id"`
	From            string `json:"from"`
	FromIncarnation int64  `json:"from_incarnation"`
	To              string `json:"to"`
	State           string `json:"state"`
	Mode            string `json:"mode"`
}

type Key[T any] struct {
	Value T
	Mod   int64
}

type handoverState struct {
	attempt  Key[Attempt]
	acquired Key[Acquired]
}

type campaignState struct {
	handoverState
	seq        Key[int64]
	hashes     Key[Hashes]
	maintained bool
}

type proposal struct {
	lease  clientv3.LeaseID
	holder string
	marker string
}

func NewStore(cfg config.Config) (*Store, error) {
	tlsConfig, err := clientTLS(cfg.Etcd)
	if err != nil {
		return nil, err
	}
	var password string
	if cfg.Etcd.PasswordFile != "" {
		data, errRead := os.ReadFile(cfg.Etcd.PasswordFile)
		if errRead != nil {
			return nil, fmt.Errorf("read etcd password file: %w", errRead)
		}
		password = strings.TrimRight(string(data), "\r\n")
		if password == "" {
			return nil, errors.New("empty etcd password file")
		}
	}
	etcd := clientv3.Config{
		Endpoints: cfg.Etcd.Endpoints, TLS: tlsConfig, Username: cfg.Etcd.Username,
		Password: password, DialTimeout: cfg.CallTimeout, Logger: zap.NewNop(),
	}
	client, err := clientv3.New(etcd)
	if err != nil {
		return nil, fmt.Errorf("create etcd client: %w", err)
	}
	store := &Store{cfg: cfg, client: client}
	for _, endpoint := range cfg.Etcd.Endpoints {
		etcd.Endpoints = []string{endpoint}
		perEndpoint, errClient := clientv3.New(etcd)
		if errClient != nil {
			store.Close()
			return nil, fmt.Errorf("create etcd renewal client: %w", errClient)
		}
		store.endpoints = append(store.endpoints, perEndpoint)
	}
	return store, nil
}

func clientTLS(cfg config.Etcd) (*tls.Config, error) {
	if cfg.CA == "" {
		return nil, nil
	}
	data, err := os.ReadFile(cfg.CA)
	if err != nil {
		return nil, fmt.Errorf("read etcd CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return nil, errors.New("etcd CA contains no certificates")
	}
	cert, err := tls.LoadX509KeyPair(cfg.Cert, cfg.Key)
	if err != nil {
		return nil, fmt.Errorf("load etcd client identity: %w", err)
	}
	return &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

func (s *Store) Close() {
	for _, client := range s.endpoints {
		_ = client.Close()
	}
	_ = s.client.Close()
}

func (s *Store) key(suffix string) string { return s.cfg.Prefix + suffix }

func (s *Store) timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.cfg.CallTimeout)
}

func (s *Store) grant(ctx context.Context) (clientv3.LeaseID, error) {
	call, cancel := s.timeout(ctx)
	defer cancel()
	response, err := s.client.Grant(call, int64(s.cfg.LeaseTTL))
	if err != nil {
		return 0, fmt.Errorf("grant private lease: %w", err)
	}
	if response.TTL != int64(s.cfg.LeaseTTL) {
		_ = s.revoke(ctx, response.ID)
		return 0, fmt.Errorf("etcd granted lease TTL %ds, want %ds", response.TTL, s.cfg.LeaseTTL)
	}
	return response.ID, nil
}

func (s *Store) revoke(ctx context.Context, lease clientv3.LeaseID) error {
	call, cancel := s.timeout(ctx)
	defer cancel()
	_, err := s.client.Revoke(call, lease)
	if err != nil && !errors.Is(err, rpctypes.ErrLeaseNotFound) {
		slog.Error("authority_revoke_failed", "node", s.cfg.Node, "lease", lease, "error", err)
		return fmt.Errorf("revoke private lease: %w", err)
	}
	slog.Info("authority_revoked", "node", s.cfg.Node, "lease", lease)
	return nil
}

type renewal struct {
	sent    int64
	latency time.Duration
	err     error
}

func (s *Store) renew(ctx context.Context, lease clientv3.LeaseID, c clock.Clock) renewal {
	replies := make(chan renewal, len(s.endpoints))
	for _, endpoint := range s.endpoints {
		go func() {
			call, cancel := s.timeout(ctx)
			defer cancel()
			sent := c.Now()
			response, err := endpoint.KeepAliveOnce(call, lease)
			if err == nil {
				switch {
				case response.ID != lease || response.TTL != int64(s.cfg.LeaseTTL):
					err = fmt.Errorf("unexpected keepalive lease ID or TTL (%ds)", response.TTL)
				case sent <= 0:
					err = errors.New("boottime unavailable")
				}
			}
			replies <- renewal{sent: sent, latency: time.Duration(c.Now() - sent), err: err}
		}()
	}
	var result renewal
	for range s.endpoints {
		select {
		case response := <-replies:
			if response.err == nil {
				// Remaining bounded calls still run, so every member receives a request.
				return response
			}
			if result.err == nil || errors.Is(response.err, rpctypes.ErrLeaseNotFound) {
				result = response
			}
		case <-ctx.Done():
			return renewal{err: ctx.Err()}
		}
	}
	return result
}

type authorityRead struct {
	owner    *mvccpb.KeyValue
	revision int64
	err      error
}

func (s *Store) readAuthority(ctx context.Context) authorityRead {
	call, cancel := s.timeout(ctx)
	defer cancel()
	response, err := s.client.Get(call, s.key(authorityKey))
	if err != nil {
		return authorityRead{err: fmt.Errorf("read authority: %w", err)}
	}
	return authorityRead{owner: first(response.Kvs), revision: response.Header.Revision}
}

func (s *Store) authority(ctx context.Context) (*mvccpb.KeyValue, error) {
	sample := s.readAuthority(ctx)
	return sample.owner, sample.err
}

func first(items []*mvccpb.KeyValue) *mvccpb.KeyValue {
	if len(items) == 0 {
		return nil
	}
	return items[0]
}

func decode[T any](kv *mvccpb.KeyValue) (Key[T], error) {
	var value Key[T]
	if kv == nil {
		return value, nil
	}
	value.Mod = kv.ModRevision
	if err := json.Unmarshal(kv.Value, &value.Value); err != nil {
		return Key[T]{}, fmt.Errorf("decode key %q: %w", kv.Key, err)
	}
	return value, nil
}

func (s *Store) read(ctx context.Context, suffixes ...string) ([]*mvccpb.KeyValue, error) {
	ops := make([]clientv3.Op, 0, len(suffixes))
	for _, suffix := range suffixes {
		ops = append(ops, clientv3.OpGet(s.key(suffix)))
	}
	call, cancel := s.timeout(ctx)
	defer cancel()
	response, err := s.client.Txn(call).Then(ops...).Commit()
	if err != nil {
		return nil, fmt.Errorf("read etcd snapshot: %w", err)
	}
	items := make([]*mvccpb.KeyValue, 0, len(suffixes))
	for _, op := range response.Responses {
		items = append(items, first(op.GetResponseRange().Kvs))
	}
	return items, nil
}

func (s *Store) campaign(ctx context.Context) (campaignState, error) {
	kvs, err := s.read(ctx, handoverKey, acquiredKey, seqKey, configKey, "maintenance/"+s.cfg.Node)
	if err != nil {
		return campaignState{}, err
	}
	attempt, err := decode[Attempt](kvs[0])
	if err != nil {
		return campaignState{}, err
	}
	marker, err := decode[Acquired](kvs[1])
	if err != nil {
		return campaignState{}, err
	}
	seq, err := decode[int64](kvs[2])
	if err != nil {
		return campaignState{}, err
	}
	hashes, err := decode[Hashes](kvs[3])
	if err != nil {
		return campaignState{}, err
	}
	return campaignState{
		handoverState: handoverState{attempt, marker}, seq: seq, hashes: hashes, maintained: kvs[4] != nil,
	}, nil
}

func (s *Store) cmpMod(suffix string, mod int64) clientv3.Cmp {
	return clientv3.Compare(clientv3.ModRevision(s.key(suffix)), "=", mod)
}

func (s *Store) cmpIncarnation(incarnation int64) clientv3.Cmp {
	return clientv3.Compare(clientv3.CreateRevision(s.key(authorityKey)), "=", incarnation)
}

func jsonValue(value any) string {
	data, _ := json.Marshal(value) // all stored values are structs with primitive fields and current timestamps
	return string(data)
}

func (s *Store) propose(lease clientv3.LeaseID, state campaignState) proposal {
	marker := Acquired{Node: s.cfg.Node}
	if state.attempt.Value.State == "committed" {
		marker.AttemptID = state.attempt.Value.ID
	}
	return proposal{
		lease: lease, holder: jsonValue(Holder{s.cfg.Node, state.seq.Value + 1, time.Now().UTC()}),
		marker: jsonValue(marker),
	}
}

func (s *Store) acquire(ctx context.Context, state campaignState, candidate proposal) (int64, error) {
	if reason := s.campaignExclusion(state); reason != "" {
		return 0, fmt.Errorf("cannot acquire: %s", reason)
	}
	if state.seq.Value < 0 || state.seq.Value == math.MaxInt64 || candidate.lease == 0 {
		return 0, errors.New("invalid sequence or lease for acquisition")
	}
	compares := []clientv3.Cmp{
		s.cmpIncarnation(0), s.cmpMod("maintenance/"+s.cfg.Node, 0),
		s.cmpMod(handoverKey, state.attempt.Mod), s.cmpMod(seqKey, state.seq.Mod),
		s.cmpMod(configKey, state.hashes.Mod),
	}
	writes := []clientv3.Op{
		clientv3.OpPut(s.key(seqKey), strconv.FormatInt(state.seq.Value+1, 10)),
		clientv3.OpPut(s.key(authorityKey), candidate.holder, clientv3.WithLease(candidate.lease)),
		clientv3.OpPut(s.key(acquiredKey), candidate.marker),
	}
	if state.hashes.Mod == 0 {
		writes = append(writes, clientv3.OpPut(s.key(configKey), jsonValue(Hashes{Active: s.cfg.ConfigHash})))
	}
	attempt := state.attempt.Value
	switch attempt.State {
	case "prepared":
		attempt.State = "cancelled"
		writes = append(writes, clientv3.OpPut(s.key(handoverKey), jsonValue(attempt)))
	case "committed":
		writes = append(writes, clientv3.OpDelete(s.key(handoverKey)))
	}
	return s.txn(ctx, compares, writes...)
}

func (s *Store) campaignExclusion(state campaignState) string {
	if state.maintained {
		return "maintenance"
	}
	hashes := state.hashes.Value
	if state.hashes.Mod != 0 && s.cfg.ConfigHash != hashes.Active && s.cfg.ConfigHash != hashes.Previous && s.cfg.ConfigHash != hashes.Staged {
		return "config_hash_ineligible"
	}
	if state.attempt.Mod == 0 {
		return ""
	}
	attempt := state.attempt.Value
	if attempt.Mode != "normal" || attempt.ID == "" || attempt.FromIncarnation <= 0 ||
		!validTarget(attempt.From, attempt.To) {
		return "handover_interlock"
	}
	switch attempt.State {
	case "cancelled", "prepared":
		return ""
	case "committed":
		if attempt.To == s.cfg.Node {
			return ""
		}
		return "handover_target_only"
	default:
		return "handover_interlock"
	}
}

func (s *Store) txn(ctx context.Context, comparisons []clientv3.Cmp, writes ...clientv3.Op) (int64, error) {
	call, cancel := s.timeout(ctx)
	defer cancel()
	response, err := s.client.Txn(call).If(comparisons...).Then(writes...).Commit()
	if err != nil {
		return 0, fmt.Errorf("commit etcd transaction: %w", err)
	}
	if !response.Succeeded {
		return 0, nil
	}
	return response.Header.Revision, nil
}

func (s *Store) confirm(ctx context.Context, candidate proposal) (*mvccpb.KeyValue, error) {
	kvs, err := s.read(ctx, authorityKey, acquiredKey)
	if err != nil {
		return nil, err
	}
	owner, marker := kvs[0], kvs[1]
	if owner == nil || owner.Lease != int64(candidate.lease) || string(owner.Value) != candidate.holder ||
		marker == nil || marker.ModRevision != owner.CreateRevision || string(marker.Value) != candidate.marker {
		return nil, nil
	}
	return owner, nil
}

func validTarget(from, to string) bool {
	return from == "a" && to == "b" || from == "b" && to == "a"
}

// Watch notifies reconciliation of authority changes. Linearizable polling runs separately.
func (s *Store) Watch(ctx context.Context, changed func()) {
	const interval = 500 * time.Millisecond
	ctx = clientv3.WithRequireLeader(ctx)
	for ctx.Err() == nil {
		cycleStarted := time.Now()
		for _, member := range s.endpoints {
			if ctx.Err() != nil {
				return
			}
			s.watchOnce(ctx, member, interval, changed)
		}
		// Avoid a tight loop when every member rejects the watch immediately.
		timer := time.NewTimer(interval - time.Since(cycleStarted))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Store) watchOnce(ctx context.Context, member *clientv3.Client, interval time.Duration, changed func()) {
	ctx, cancel := context.WithCancel(ctx)
	stream := member.Watch(ctx, s.key(authorityKey), clientv3.WithProgressNotify(), clientv3.WithCreatedNotify())
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				call, cancelCall := s.timeout(ctx)
				_ = member.RequestProgress(call)
				cancelCall()
			}
		}
	}()
	defer func() {
		cancel()
		<-progressDone
	}()

	timer := time.NewTimer(2 * interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case response, ok := <-stream:
			if !ok || response.Err() != nil {
				return
			}
			timer.Reset(2 * interval)
			if response.Created || len(response.Events) != 0 {
				changed()
			}
		}
	}
}
