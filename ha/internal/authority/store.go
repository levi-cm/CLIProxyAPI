package authority

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
)

const (
	authorityKey = "authority"
	heartbeatKey = "authority-hb"
	releasedKey  = "authority-released"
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

// Beat is the value of the heartbeat key: the incarnation it proved and the
// writer's timing bounds, so a standby can cover a writer whose self-fence
// deadline or clock rate bound is larger than its own.
type Beat struct {
	Node         string `json:"holder"`
	Incarnation  int64  `json:"incarnation"`
	SelfFence    int64  `json:"self_fence_ns,omitempty"`
	ClockRatePPM int64  `json:"max_clock_rate_ppm,omitempty"`
}

// Release is the value of the release key: the incarnation whose holder is
// fenced. Heartbeats never write this key, so a late heartbeat cannot hide it.
type Release struct {
	Node     string `json:"holder"`
	Released int64  `json:"released"`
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

// proposal is one acquisition attempt. from and beat are the authority and
// heartbeat ModRevisions it compares; 0 means the key is absent.
type proposal struct {
	holder string
	marker string
	seq    Key[int64]
	from   int64
	beat   int64
}

// gRPC connection settings. Keepalive drops a black-holed connection within
// keepAliveTime+keepAliveTimeout, so the balancer stops picking it; etcd
// rejects pings more often than every 5 s by default. Reconnect attempts are
// bounded so a client redials soon after the network heals: gRPC's default
// backoff grows to 120 s and gives each attempt 20 s.
const (
	keepAliveTime    = 5 * time.Second
	keepAliveTimeout = time.Second
)

var reconnect = grpc.ConnectParams{
	Backoff:           backoff.Config{BaseDelay: 100 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 500 * time.Millisecond},
	MinConnectTimeout: time.Second,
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
		DialKeepAliveTime: keepAliveTime, DialKeepAliveTimeout: keepAliveTimeout,
		DialOptions: []grpc.DialOption{grpc.WithConnectParams(reconnect)},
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
			return nil, fmt.Errorf("create etcd watch client: %w", errClient)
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

// heartbeat proves that incarnation still owns authority. It returns false
// with no error when the compare failed, which means authority has changed.
// An error is ambiguous: the write may still commit later.
func (s *Store) heartbeat(ctx context.Context, incarnation int64) (bool, error) {
	beat := Beat{
		Node: s.cfg.Node, Incarnation: incarnation, SelfFence: int64(s.cfg.SelfFence), ClockRatePPM: s.cfg.MaxClockRatePPM,
	}
	rev, err := s.txn(ctx, []clientv3.Cmp{s.cmpIncarnation(incarnation)}, clientv3.OpPut(s.key(heartbeatKey), jsonValue(beat)))
	return rev != 0, err
}

// release tells the standby that incarnation is fenced, so it may take over
// without waiting. Call it only after the local proxy fence is confirmed. It
// reports whether the release applied; false means authority has changed.
func (s *Store) release(ctx context.Context, incarnation int64) (bool, error) {
	rev, err := s.txn(ctx, []clientv3.Cmp{s.cmpIncarnation(incarnation)},
		clientv3.OpPut(s.key(releasedKey), jsonValue(Release{Node: s.cfg.Node, Released: incarnation})))
	if err != nil {
		return false, fmt.Errorf("release authority: %w", err)
	}
	return rev != 0, nil
}

// authorityRead is one snapshot of the authority, heartbeat and release keys.
// at is the local boottime when the reply arrived, which is never earlier
// than the commit of anything the snapshot contains.
type authorityRead struct {
	owner    *mvccpb.KeyValue
	beat     *mvccpb.KeyValue
	released *mvccpb.KeyValue
	revision int64
	at       int64
	err      error
}

func (s *Store) readAuthority(ctx context.Context) authorityRead {
	call, cancel := s.timeout(ctx)
	defer cancel()
	response, err := s.client.Txn(call).Then(clientv3.OpGet(s.key(authorityKey)), clientv3.OpGet(s.key(heartbeatKey)),
		clientv3.OpGet(s.key(releasedKey))).Commit()
	if err != nil {
		return authorityRead{err: fmt.Errorf("read authority: %w", err)}
	}
	return authorityRead{
		owner: first(response.Responses[0].GetResponseRange().Kvs), beat: first(response.Responses[1].GetResponseRange().Kvs),
		released: first(response.Responses[2].GetResponseRange().Kvs), revision: response.Header.Revision,
	}
}

// releasedIncarnation reports the incarnation the snapshot shows as released,
// or 0. With the authority key absent, it is the heartbeat's incarnation if
// that was released, for example by a committed handover.
func (r authorityRead) releasedIncarnation() int64 {
	release, err := decode[Release](r.released)
	if err != nil || release.Value.Released == 0 {
		return 0
	}
	current := int64(0)
	if r.owner != nil {
		current = r.owner.ModRevision
	} else if beat, errBeat := decode[Beat](r.beat); errBeat == nil {
		current = beat.Value.Incarnation
	}
	if release.Value.Released != current {
		return 0
	}
	return current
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

// cmpIncarnation compares the authority key's ModRevision, which is the
// incarnation. Only an acquisition writes the key; 0 means it is absent.
func (s *Store) cmpIncarnation(incarnation int64) clientv3.Cmp {
	return clientv3.Compare(clientv3.ModRevision(s.key(authorityKey)), "=", incarnation)
}

func jsonValue(value any) string {
	data, _ := json.Marshal(value) // all stored values are structs with primitive fields and current timestamps
	return string(data)
}

func (s *Store) propose(state campaignState, from, beat int64) proposal {
	marker := Acquired{Node: s.cfg.Node}
	if state.attempt.Value.State == "committed" {
		marker.AttemptID = state.attempt.Value.ID
	}
	return proposal{
		holder: jsonValue(Holder{s.cfg.Node, state.seq.Value + 1, time.Now().UTC()}),
		marker: jsonValue(marker), seq: state.seq, from: from, beat: beat,
	}
}

func (s *Store) acquire(ctx context.Context, state campaignState, candidate proposal) (int64, error) {
	if reason := s.campaignExclusion(state); reason != "" {
		return 0, fmt.Errorf("cannot acquire: %s", reason)
	}
	if state.seq.Value < 0 || state.seq.Value == math.MaxInt64 || candidate.seq != state.seq || candidate.from < 0 {
		return 0, errors.New("invalid sequence or proposal for acquisition")
	}
	compares := []clientv3.Cmp{
		// A lease-backed key belongs to an older build that extends its grant
		// with keepalives this node cannot see. Only its deletion frees it.
		s.cmpIncarnation(candidate.from), clientv3.Compare(clientv3.LeaseValue(s.key(authorityKey)), "=", 0),
		// An acquisition must see the same heartbeat it waited for.
		s.cmpMod(heartbeatKey, candidate.beat),
		s.cmpMod("maintenance/"+s.cfg.Node, 0),
		s.cmpMod(handoverKey, state.attempt.Mod), s.cmpMod(seqKey, state.seq.Mod),
		s.cmpMod(configKey, state.hashes.Mod),
	}
	// The new incarnation starts without a heartbeat or release, so a
	// heartbeat revision is always newer than the incarnation it proves.
	writes := []clientv3.Op{
		clientv3.OpPut(s.key(seqKey), strconv.FormatInt(state.seq.Value+1, 10)),
		clientv3.OpPut(s.key(authorityKey), candidate.holder),
		clientv3.OpPut(s.key(acquiredKey), candidate.marker),
		clientv3.OpDelete(s.key(heartbeatKey)),
		clientv3.OpDelete(s.key(releasedKey)),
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

// settle resolves an acquisition with an ambiguous reply. If the sequence is
// unchanged, rewriting it makes the pending transaction fail forever. Otherwise
// it reports the incarnation if the proposal is the current authority.
func (s *Store) settle(ctx context.Context, candidate proposal) (int64, error) {
	call, cancel := s.timeout(ctx)
	defer cancel()
	response, err := s.client.Txn(call).If(s.cmpMod(seqKey, candidate.seq.Mod)).
		Then(clientv3.OpPut(s.key(seqKey), strconv.FormatInt(candidate.seq.Value, 10))).
		Else(clientv3.OpGet(s.key(authorityKey)), clientv3.OpGet(s.key(acquiredKey))).Commit()
	if err != nil {
		return 0, fmt.Errorf("settle acquisition: %w", err)
	}
	if response.Succeeded {
		return 0, nil
	}
	owner, marker := first(response.Responses[0].GetResponseRange().Kvs), first(response.Responses[1].GetResponseRange().Kvs)
	if owner == nil || string(owner.Value) != candidate.holder ||
		marker == nil || marker.ModRevision != owner.ModRevision || string(marker.Value) != candidate.marker {
		return 0, nil
	}
	return owner.ModRevision, nil
}

func validTarget(from, to string) bool {
	return from == "a" && to == "b" || from == "b" && to == "a"
}

// Watch notifies reconciliation of authority changes and releases. Its
// prefix covers the authority, heartbeat and release keys. Plain heartbeats
// are left to the linearizable poll, which runs separately.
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
	stream := member.Watch(ctx, s.key(authorityKey), clientv3.WithPrefix(), clientv3.WithProgressNotify(), clientv3.WithCreatedNotify())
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
			if response.Created || s.significant(response.Events) {
				changed()
			}
		}
	}
}

// significant reports whether events contain anything but plain heartbeats.
func (s *Store) significant(events []*clientv3.Event) bool {
	for _, event := range events {
		if string(event.Kv.Key) != s.key(heartbeatKey) || event.Type != mvccpb.PUT {
			return true
		}
	}
	return false
}
