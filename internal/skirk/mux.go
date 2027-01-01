package skirk

import (
	"bytes"
	"container/list"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	muxMagic                     = "SKM4"
	muxVersion                   = byte(4)
	muxBatchHeaderSize           = 7
	muxFrameHeaderSize           = 21
	muxFrameOpen                 = byte(1)
	muxFrameData                 = byte(2)
	muxFrameFIN                  = byte(3)
	muxFrameRST                  = byte(4)
	muxFrameMetadataCapability   = byte(5)
	muxLaneCount                 = 4
	muxMaxFrames                 = 512
	muxMinBatch                  = 64 * 1024
	muxMaxBatch                  = 4 * 1024 * 1024
	muxNormalFairBatch           = 1 * 1024 * 1024
	muxNormalBulkBatch           = 4 * 1024 * 1024
	muxInlineFirst               = 16 * 1024
	muxInlineSealedMaxBytes      = 8 * 1024
	muxPendingFrameLimit         = 4096
	muxUrgentFrameQueue          = 1024
	muxNormalFrameQueue          = 128
	muxNormalFrameQueueHard      = muxNormalFrameQueue * 4
	muxNormalStreamQueue         = 16
	muxNormalLaneQueueBytes      = 64 * 1024 * 1024
	muxNormalStreamQueueBytes    = 16 * 1024 * 1024
	muxUrgentUploadQueue         = 32
	muxNormalUploadQueue         = 1
	muxStreamInbound             = 64
	muxStreamInboundPause        = muxStreamInbound * 3 / 4
	muxReceiveQueue              = 8192
	muxNormalReceiveQueueBytes   = 64 * 1024 * 1024
	muxNormalReceiveGlobalBytes  = 256 * 1024 * 1024
	muxPendingStreamBytes        = 64 * 1024 * 1024
	muxPendingGlobalBytes        = 256 * 1024 * 1024
	muxStreamPendingFrames       = 4096
	muxStreamPendingBytes        = 64 * 1024 * 1024
	muxStreamPauseFrames         = 64
	muxStreamPauseBytes          = 8 * 1024 * 1024
	muxProcessMaxRetries         = 8
	muxUploadMaxRetries          = 8
	muxStartupCatchup            = 30 * time.Second
	muxListLookback              = 8 * time.Second
	muxRepairListLookback        = 30 * time.Second
	muxFreshClassListPages       = 4
	muxAdaptiveCombinedListPages = 4
	muxTargetedGapRepairPages    = 16
	muxClosedStreamTTL           = 2 * time.Minute
	muxClosedStreamLimit         = 100000
	muxRetryDelayMax             = 5 * time.Second
	muxNormalStreamInflight      = 6
	muxNormalStreamInflightBytes = muxNormalStreamInflight * muxNormalBulkBatch
	muxNormalSmallBatchDelay     = 50 * time.Millisecond
	muxUrgentCoalesceBatch       = 128 * 1024
	muxUrgentCoalesceDelay       = 25 * time.Millisecond
	muxUrgentCoalesceStreams     = 32
	muxPriorityStreamBytes       = 64 * 1024
	muxUploadPriorityBurst       = 4
	muxUploadIDPoolSize          = 64
	muxStorageQuotaMaxAttempts   = 5
	muxStorageQuotaRetryBase     = 2 * time.Second
	muxStorageQuotaRetryMax      = 15 * time.Second
	muxStorageCleanupCooldown    = time.Minute
	muxPriorityDownloadHedge     = 1500 * time.Millisecond
	muxNormalActivePollInterval  = 2 * time.Second
	muxNormalActivePollMin       = 500 * time.Millisecond
	muxReceiveGapRepairInterval  = 2 * time.Second
	muxReceiveGapTimeout         = 2 * time.Minute
	muxTargetedGapRepairInitial  = 3
	muxTargetedGapRepairEvery    = 10
	muxPendingOpenRepairInterval = 2 * time.Second
	muxPendingOpenRepairSlow     = 10 * time.Second
	muxPendingOpenRepairInitial  = time.Second
	muxPendingOpenRepairBudget   = 2
	muxPendingOpenRepairWindow   = time.Second
	muxPendingOpenTimeoutBudget  = 8
	muxExitOpenDialConcurrency   = 64
	muxExitOpenPendingLimit      = 2 * muxExitOpenDialConcurrency
	muxExitInitialWriteTimeout   = 10 * time.Second
	muxClientFinalDrainDelay     = 5 * time.Second
	cleanupRetryMaxAttempts      = 5
	cleanupRetryQueueMax         = muxReceiveQueue
	cleanupRetryBaseDelay        = 2 * time.Second
	cleanupRetryMaxDelay         = 16 * time.Second
)

// Seal adds the envelope header and the AES-GCM tag to a full mux batch.
const muxMaxSealedBatch = muxMaxBatch + headerLen + 16

// A receive worker may decode up to 512 frames after its per-stream admission
// check. Keep the extra handoff finite if the local socket stalls.
const (
	muxStreamDeferredFrames = muxMaxFrames
	muxStreamDeferredBytes  = 8 * 1024 * 1024
	muxGlobalDeferredFrames = muxReceiveQueue
	muxGlobalDeferredBytes  = 64 * 1024 * 1024
	muxGlobalInboundFrames  = muxReceiveQueue
	muxGlobalInboundBytes   = 64 * 1024 * 1024
	muxSmallReadBuffer      = 32 * 1024
	muxLargeReadBudgetBytes = 64 * 1024 * 1024
	muxLargeReadIdleTimeout = 2 * time.Second
)

type muxBufferedBudget struct {
	frames int
	bytes  int
}

const (
	muxPriorityRetryProbeLimit    = 4
	muxPriorityRetryProbeInterval = 30 * time.Second
)

var errMuxObjectTooLarge = errors.New("mux object exceeds sealed batch limit")

const (
	muxSparsePriorityMaxPayload    = 4 * 1024
	muxSparsePriorityIdleGap       = 750 * time.Millisecond
	muxSparsePriorityMinInterval   = 2 * time.Second
	muxSparsePriorityGlobalBurst   = 8
	muxSparsePriorityGlobalRefill  = 250 * time.Millisecond
	muxInteractionEpochDuration    = 6 * time.Second
	muxInteractionEpochBytes       = 16 * 1024
	muxInteractionEpochMinInterval = 200 * time.Millisecond
	muxInteractionWaitTTL          = time.Second
	muxInteractionWaiterMax        = 128
)

type muxInteractionWaiter struct {
	stream   *muxStream
	lastSeen time.Time
	attempts uint8
}

type muxFrame struct {
	Kind       byte
	ClientID   string
	RunID      string
	StreamID   uint64
	Seq        uint64
	Payload    []byte
	EnqueuedAt time.Time
	Priority   bool
	Ack        *muxFrameAck

	normalOwner   *muxStream      // Local bookkeeping; never encoded into the object.
	sendContext   context.Context // Canceled only on an abort, not a graceful FIN.
	normalReceive bool            // Authenticated normal object; may wait for its writer.
	recvCredit    bool            // This pending frame owns aggregate reassembly credit.
}

type muxFrameAck struct {
	once sync.Once
	ch   chan error
}

func newMuxFrameAck() *muxFrameAck {
	return &muxFrameAck{ch: make(chan error, 1)}
}

func (a *muxFrameAck) complete(err error) {
	if a == nil {
		return
	}
	a.once.Do(func() {
		a.ch <- err
		close(a.ch)
	})
}

func completeMuxFrameAcks(frames []muxFrame, err error) {
	for _, frame := range frames {
		frame.Ack.complete(err)
		if frame.normalOwner != nil {
			frame.normalOwner.normalPending.Add(-1)
		}
	}
}

type muxObjectMeta struct {
	Name            string
	ID              string
	SlotSealed      []byte
	SlotSeq         uint64
	SlotLink        *muxSlotLink
	SlotAlternates  []muxObjectMeta
	InlineData      []byte
	MetadataOnly    bool
	ClientID        string
	RunID           string
	Epoch           string
	Transport       string
	StreamID        uint64
	StreamIDs       []uint64
	Lane            int
	Seq             uint64
	Priority        bool
	Plane           string
	PlainBytes      int
	FrameMinSeq     uint64
	FrameMaxSeq     uint64
	FrameRangeKnown bool
	Updated         time.Time
	Attempts        int
}

type muxReceiveGapState struct {
	firstSeen   time.Time
	lastRepair  time.Time
	meta        muxObjectMeta
	expected    uint64
	nextMinSeq  uint64
	nextMaxSeq  uint64
	repairCount int
}

type muxSlotDigestClaim struct {
	digest  [32]byte
	expires time.Time
}

type muxSlotDigestOrderEntry struct {
	name    string
	expires time.Time
}

type cleanupRetryWork struct {
	task     cleanupTask
	attempts int
	readyAt  time.Time
}

type muxReceiveGapDecision struct {
	meta          muxObjectMeta
	expected      uint64
	pendingFrames int
	pendingBytes  int
	repair        bool
	timeout       bool
	age           time.Duration
	repairCount   int
}

func (m muxObjectMeta) key() muxStreamKey {
	return muxStreamKey{ClientID: m.ClientID, RunID: m.RunID, StreamID: m.StreamID}
}

func (m muxObjectMeta) streamKeys() []muxStreamKey {
	if len(m.StreamIDs) == 0 {
		if m.StreamID == 0 {
			return nil
		}
		return []muxStreamKey{m.key()}
	}
	keys := make([]muxStreamKey, 0, len(m.StreamIDs))
	seen := map[uint64]struct{}{}
	for _, streamID := range m.StreamIDs {
		if streamID == 0 {
			continue
		}
		if _, ok := seen[streamID]; ok {
			continue
		}
		seen[streamID] = struct{}{}
		keys = append(keys, muxStreamKey{ClientID: m.ClientID, RunID: m.RunID, StreamID: streamID})
	}
	return keys
}

func (m muxObjectMeta) normalReceiveBytes() int {
	if m.PlainBytes > 0 {
		return m.PlainBytes
	}
	return muxMinBatch
}

type muxStreamKey struct {
	ClientID string
	RunID    string
	StreamID uint64
}

type muxPriorityRetryKey struct {
	name string
	id   string
}

type muxPriorityRetryState struct {
	addedAt time.Time
	// Poll sequence keeps same-poll retries out of exact-ID verification even
	// when the platform clock reports identical timestamps for separate polls.
	addedPoll     uint64
	lastProbe     time.Time
	notFoundCount uint8
}

type driveMux struct {
	t         *Tunnel
	role      string
	sendDir   byte
	recvDir   byte
	epoch     string
	transport string

	sparsePriorityMu     sync.Mutex
	sparsePriorityTokens int
	sparsePriorityAt     time.Time
	interactionWaiters   *list.List
	interactionWaitIndex map[*muxStream]*list.Element

	lanes []*muxLane

	streamsMu           sync.Mutex
	streams             map[muxStreamKey]*muxStream
	metadataCapsMu      sync.Mutex
	metadataCaps        map[muxStreamKey]muxMetadataCapability
	slotsMu             sync.Mutex
	slots               map[muxSlotRunKey]*muxSlotLink
	slotPending         map[muxSlotRunKey]struct{}
	slotStopped         bool
	slotAsyncMu         sync.Mutex
	slotAsyncPending    map[muxStreamKey]int
	slotAsyncCount      int
	slotSetupDone       chan struct{}
	opening             map[muxStreamKey]context.CancelFunc
	closed              map[muxStreamKey]time.Time
	closedLastPrune     time.Time
	closedOverflowUntil time.Time
	pendingMu           sync.Mutex
	pending             map[muxStreamKey][]muxFrame
	pendingBytes        map[muxStreamKey]int
	pendingFirstSeen    map[muxStreamKey]time.Time
	pendingLastRepair   map[muxStreamKey]time.Time
	pendingRepairs      map[muxStreamKey]int
	pendingRepairAt     time.Time
	pendingRepairUsed   int
	pendingTimeoutAt    time.Time
	pendingTimeoutUsed  int
	pendingTotalBytes   int
	reassemblyFrames    int // Charged alongside unopened-stream data under pendingMu.
	reassemblyBytes     int
	active              atomic.Int64
	largeReadMu         sync.Mutex
	largeReadBytes      int

	seenMu           sync.Mutex
	seen             map[string]struct{}
	seenOrder        []string
	seenHead         int
	queued           map[string]struct{}
	queuedSlot       map[string]struct{}
	deferredPhysical map[string]map[string]muxObjectMeta
	deferredOverflow map[string]muxObjectMeta
	knownIDs         map[string]map[string]struct{}
	primaryIDs       map[string]string
	processed        map[string]struct{}
	slotDigests      map[string]muxSlotDigestClaim
	slotDigestOrder  []muxSlotDigestOrderEntry
	slotVerifySlots  chan struct{}

	listMu        sync.Mutex
	listSince     time.Time
	listPageToken string
	listPartial   bool
	// Saved from the first page of a normal-class scan. New objects seen
	// while following its page token must be queried again after completion.
	normalListScanSince time.Time

	priorityListMu        sync.Mutex
	priorityListSince     time.Time
	priorityListPageToken string
	priorityListScanSince time.Time
	priorityListPartial   bool
	priorityRetryObjects  map[muxPriorityRetryKey]muxPriorityRetryState
	adaptivePollSequence  atomic.Uint64
	normalListLastPoll    time.Time
	normalListRetryHead   bool // Owned by the receive loop, like normalListLastPoll.
	clientFinalDrainAt    atomic.Int64
	fatalOnce             sync.Once
	fatalDone             chan struct{}
	fatalCause            error
	runCancel             context.CancelFunc
	dialExit              func(context.Context, string) (net.Conn, error)
	exitDNS               *previewDNS
	sharedUDP             *pilotSharedClient

	recvWake                    chan struct{}
	recvUrgent                  chan muxObjectMeta
	recvNormalReady             chan muxStreamKey
	recvNormalMu                sync.Mutex
	recvNormalFlows             map[muxStreamKey][]muxObjectMeta
	recvNormalQueuedBytes       map[muxStreamKey]int
	recvNormalQueuedTotal       int
	recvNormalActive            map[muxStreamKey]int
	recvNormalActiveBytes       map[muxStreamKey]int
	recvNormalSent              map[muxStreamKey]bool
	recvGaps                    map[muxStreamKey]muxReceiveGapState
	deferredBudgetMu            sync.Mutex
	deferredByStream            map[*muxStream]muxBufferedBudget
	deferredBudgetFrames        int
	deferredBudgetBytes         int
	inboundBudgetMu             sync.Mutex
	inboundByStream             map[*muxStream]muxBufferedBudget
	inboundBudgetFrames         int
	inboundBudgetBytes          int
	cleanupQueue                chan cleanupTask
	cleanupKick                 chan struct{}
	cleanupOverflow             chan struct{}
	cleanupProgress             chan struct{}
	cleanupDeleted              atomic.Int64
	storageCleanupMu            sync.Mutex
	storageCleanupLast          time.Time
	exitOpenSlots               chan struct{}
	exitOpenCapacityRejected    atomic.Uint64
	startedAt                   time.Time
	uploadIDMu                  sync.Mutex
	uploadIDPool                []string
	uploadIDReserveDisabledTill time.Time
	laneAEADMu                  sync.RWMutex
	laneAEADs                   map[muxLaneAEADKey]cipher.AEAD
}

type muxLaneAEADKey struct {
	transport string
	direction byte
	clientID  string
	runID     string
	lane      int
	epoch     string
}

const muxLaneAEADCacheLimit = 256

func (m *driveMux) laneAEAD(transport string, direction byte, clientID, runID string, lane int, epoch string) (cipher.AEAD, error) {
	normTransport := normalizeMuxTransport(transport)
	cacheEpoch := ""
	if normTransport == "muxv5" {
		cacheEpoch = epoch
	}
	key := muxLaneAEADKey{
		transport: normTransport,
		direction: direction,
		clientID:  clientID,
		runID:     runID,
		lane:      lane,
		epoch:     cacheEpoch,
	}
	m.laneAEADMu.RLock()
	if m.laneAEADs != nil {
		if aead, ok := m.laneAEADs[key]; ok {
			m.laneAEADMu.RUnlock()
			return aead, nil
		}
	}
	m.laneAEADMu.RUnlock()

	var derived []byte
	var err error
	if normTransport == "muxv5" {
		derived, err = DeriveMuxLaneKeyV5(m.t.Secret, m.t.SessionID, direction, clientID, runID, lane, epoch)
	} else {
		derived, err = DeriveMuxLaneKeyV4(m.t.Secret, m.t.SessionID, direction, clientID, runID, lane)
	}
	if err != nil {
		return nil, err
	}
	aead, err := NewEnvelopeAEAD(derived)
	if err != nil {
		return nil, err
	}
	m.laneAEADMu.Lock()
	if m.laneAEADs != nil {
		if existing, ok := m.laneAEADs[key]; ok {
			m.laneAEADMu.Unlock()
			return existing, nil
		}
	}
	if m.laneAEADs == nil || len(m.laneAEADs) >= muxLaneAEADCacheLimit {
		m.laneAEADs = make(map[muxLaneAEADKey]cipher.AEAD, 16)
	}
	m.laneAEADs[key] = aead
	m.laneAEADMu.Unlock()
	return aead, nil
}

type muxLane struct {
	mux                 *driveMux
	idx                 int
	urgent              chan muxFrame
	urgentUpload        chan []muxFrame
	upload              chan []muxFrame
	normalWake          chan struct{}
	normalMu            sync.Mutex
	normalQueues        map[muxStreamKey][]muxFrame
	normalQueueBytes    map[muxStreamKey]int
	normalQueueFirstAt  map[muxStreamKey]time.Time
	normalQueuedStreams map[muxStreamKey]bool
	normalOrder         []muxStreamKey
	normalQueuedFrames  int
	normalQueuedBytes   int
	seq                 atomic.Uint64
}

type driveQuotaWaitStore interface {
	WaitForDriveQuota(ctx context.Context, op string) error
}

type muxPreparedUpload struct {
	frames       []muxFrame
	priority     bool
	seq          uint64
	name         string
	raw          []byte
	sealed       []byte
	minSeq       uint64
	maxSeq       uint64
	driveID      string
	metadataOnly bool
}

type muxStream struct {
	id       uint64
	clientID string
	runID    string
	mux      *driveMux
	conn     net.Conn

	inbound chan []byte
	// The existing writer goroutine drains inbound before deferredInbound.
	// Delivery workers never wait for a stalled local socket. Only that stream
	// is closed if the additional bounded handoff fills.
	deferredInbound      [][]byte
	deferredInboundBytes int
	deferredInboundCount atomic.Int64
	deferredWake         chan struct{}
	done                 chan struct{}
	once                 sync.Once
	ready                atomic.Bool
	sendContext          context.Context
	cancelSend           context.CancelFunc

	deliverMu              sync.Mutex
	mu                     sync.Mutex
	localReadDone          bool
	remoteReadDone         bool
	openedAt               time.Time
	targetLog              string
	targetID               string
	observeMu              sync.RWMutex
	firstSendLogged        atomic.Bool
	firstRecvLogged        atomic.Bool
	sendSeq                atomic.Uint64
	sendPayloadBytes       atomic.Int64
	recvPayloadBytes       atomic.Int64
	sendClassMu            sync.Mutex
	prioritySent           int64
	priorityDemoted        bool
	lastPayloadAt          time.Time
	lastSparseAt           time.Time
	interactionUntil       time.Time
	interactionBudgetUntil time.Time
	interactionBytes       int
	lastInteractionAt      time.Time
	normalPending          atomic.Int64
	recvExpected           uint64
	recvPending            map[uint64]muxFrame
	recvPendingBytes       int
	recvPendingCredit      muxBufferedBudget
	recvWriterBacklog      atomic.Bool
	recvFINQueued          bool
}

func newDriveMux(t *Tunnel, role string, sendDir, recvDir byte) (*driveMux, error) {
	if value := strings.TrimSpace(t.Transport); value != "" && value != "muxv4" && value != "muxv5" {
		return nil, fmt.Errorf("unsupported mux transport %q", value)
	}
	transport := strings.TrimSpace(t.Transport)
	if transport == "" {
		transport = "muxv5"
	}
	epoch, err := randomMuxEpochForTransport(transport)
	if err != nil {
		return nil, err
	}
	startedAt := time.Now().UTC().Add(-muxStartupCatchup)
	m := &driveMux{
		t:                     t,
		role:                  role,
		sendDir:               sendDir,
		recvDir:               recvDir,
		epoch:                 epoch,
		transport:             transport,
		streams:               map[muxStreamKey]*muxStream{},
		opening:               map[muxStreamKey]context.CancelFunc{},
		closed:                map[muxStreamKey]time.Time{},
		pending:               map[muxStreamKey][]muxFrame{},
		pendingBytes:          map[muxStreamKey]int{},
		seen:                  map[string]struct{}{},
		queued:                map[string]struct{}{},
		knownIDs:              map[string]map[string]struct{}{},
		primaryIDs:            map[string]string{},
		processed:             map[string]struct{}{},
		listSince:             startedAt,
		recvWake:              make(chan struct{}, 1),
		fatalDone:             make(chan struct{}),
		recvUrgent:            make(chan muxObjectMeta, muxReceiveQueue),
		recvNormalReady:       make(chan muxStreamKey, muxReceiveQueue),
		recvNormalFlows:       map[muxStreamKey][]muxObjectMeta{},
		recvNormalQueuedBytes: map[muxStreamKey]int{},
		recvNormalActive:      map[muxStreamKey]int{},
		recvNormalActiveBytes: map[muxStreamKey]int{},
		recvNormalSent:        map[muxStreamKey]bool{},
		recvGaps:              map[muxStreamKey]muxReceiveGapState{},
		cleanupQueue:          make(chan cleanupTask, muxReceiveQueue),
		cleanupKick:           make(chan struct{}, 1),
		cleanupOverflow:       make(chan struct{}, cleanupOverflowWorkers),
		cleanupProgress:       make(chan struct{}, 1),
		exitOpenSlots:         make(chan struct{}, muxExitOpenDialConcurrency),
		startedAt:             startedAt,
	}
	for i := 0; i < muxLaneCount; i++ {
		m.lanes = append(m.lanes, newMuxLane(m, i))
	}
	return m, nil
}

func (m *driveMux) reportTerminalTransportError(ctx context.Context, err error) bool {
	if m == nil || m.fatalDone == nil || ctx.Err() != nil ||
		(!IsTerminalOAuthTokenError(err) && !errors.Is(err, ErrDriveClockSkew) && !errors.Is(err, ErrDriveClockUnverified)) {
		return false
	}
	m.fatalOnce.Do(func() {
		m.fatalCause = err
		close(m.fatalDone)
	})
	return true
}

func newMuxLane(m *driveMux, idx int) *muxLane {
	return &muxLane{
		mux:                 m,
		idx:                 idx,
		urgent:              make(chan muxFrame, muxUrgentFrameQueue),
		urgentUpload:        make(chan []muxFrame, muxUrgentUploadQueue),
		upload:              make(chan []muxFrame, muxNormalUploadQueue),
		normalWake:          make(chan struct{}, 1),
		normalQueues:        map[muxStreamKey][]muxFrame{},
		normalQueueBytes:    map[muxStreamKey]int{},
		normalQueueFirstAt:  map[muxStreamKey]time.Time{},
		normalQueuedStreams: map[muxStreamKey]bool{},
	}
}

func normalizeMuxTransport(transport string) string {
	if strings.TrimSpace(transport) == "muxv5" {
		return "muxv5"
	}
	return "muxv4"
}

func (t *Tunnel) serveMuxClient(ctx context.Context, listen string) error {
	t.setRole("client")
	if strings.TrimSpace(t.ClientID) == "" || strings.TrimSpace(t.RunID) == "" {
		return errors.New("client id and run id are required for client transport")
	}
	mux, err := t.getClientMux(ctx)
	if err != nil {
		return err
	}
	var dns *previewDNS
	if t.udpPreview != nil && t.udpPreview.remoteDNSEnabled {
		dnsCtx, cancelDNS := context.WithCancel(ctx)
		defer cancelDNS()
		dns = newPreviewDNS(dnsCtx, mux)
	}
	server := SOCKSServer{
		Listen: listen,
		Logger: t.Logger,
		Handler: func(connCtx context.Context, target string, conn net.Conn) {
			if dns != nil && target == previewDNSAddress {
				dns.serveTCP(connCtx, conn)
				return
			}
			if err := mux.openClientStream(connCtx, target, conn); err != nil && t.Logger != nil {
				t.Logger.Printf("client stream target=%s failed: %s", targetFingerprint(target), errorSummary(err))
			}
		},
	}
	if t.udpPreview != nil {
		server.udpPreview = func(ctx context.Context, req socksRequest, conn net.Conn) bool {
			return t.udpPreview.serveClient(ctx, mux, req, conn, dns)
		}
	}
	return t.serveClientListener(ctx, mux, server.Serve)
}

func (t *Tunnel) serveClientListener(ctx context.Context, mux *driveMux, serve func(context.Context) error) error {
	defer t.releaseClientMux(mux)
	listenerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() { serveErr <- serve(listenerCtx) }()
	select {
	case err := <-serveErr:
		select {
		case <-mux.fatalDone:
			mux.stopClient()
			return mux.fatalCause
		default:
			return err
		}
	case <-mux.fatalDone:
		cancel()
		mux.stopClient()
		<-serveErr
		return mux.fatalCause
	}
}

func (m *driveMux) stopClient() {
	if m.runCancel != nil {
		m.runCancel()
	}
	m.closeAll()
	m.stopSlotLinks()
}

func (t *Tunnel) getClientMux(ctx context.Context) (*driveMux, error) {
	t.muxMu.Lock()
	defer t.muxMu.Unlock()
	if t.clientMux != nil {
		t.clientMuxListeners++
		return t.clientMux, nil
	}
	mux, err := newDriveMux(t, "client", DirectionUp, DirectionDown)
	if err != nil {
		return nil, err
	}
	// The SOCKS and HTTP listeners share this mux, but can have different
	// lifetimes. The final listener release cancels the workers.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	mux.runCancel = cancel
	if t.udpPreview != nil && t.udpPreview.sharedUDP {
		mux.sharedUDP = &pilotSharedClient{
			maxAssociations: pilotSharedAssociationLimit(t.udpPreview.sharedLimit),
			ctx:             runCtx, open: func(leaseCtx context.Context) (*pilotClientLease, error) {
				return t.udpPreview.openClientLease(leaseCtx, mux)
			},
			onLimit: func() { t.udpPreview.associationLimitHits.Add(1) },
		}
	}
	mux.start(runCtx)
	t.clientMux = mux
	t.clientMuxListeners = 1
	return mux, nil
}

func (t *Tunnel) releaseClientMux(mux *driveMux) {
	t.muxMu.Lock()
	if t.clientMux != mux {
		t.muxMu.Unlock()
		return
	}
	t.clientMuxListeners--
	if t.clientMuxListeners > 0 {
		t.muxMu.Unlock()
		return
	}
	t.clientMux = nil
	t.muxMu.Unlock()
	mux.stopClient()
}

func (t *Tunnel) serveMuxExit(ctx context.Context) error {
	t.setRole("exit")
	mux, err := newDriveMux(t, "exit", DirectionDown, DirectionUp)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if t.udpPreview != nil && t.udpPreview.remoteDNSEnabled {
		mux.exitDNS = t.exitDNSUpstream.open(runCtx, t.ExitProxy)
	}
	mux.start(runCtx)
	select {
	case <-ctx.Done():
	case <-mux.fatalDone:
		err = mux.fatalCause
	}
	cancel()
	mux.closeAll()
	mux.stopSlotLinks()
	return err
}

func (m *driveMux) start(ctx context.Context) {
	if m.role == "client" && m.t.MetadataSlotV1 {
		// Prewarm without delaying any application OPEN. If setup is still
		// pending, that OPEN proceeds as ordinary immutable muxv4.
		m.slotSetupDone = make(chan struct{})
		go func() {
			defer close(m.slotSetupDone)
			m.ensureClientSlot(ctx)
		}()
	}
	for _, lane := range m.lanes {
		go lane.runBatchLoop(ctx)
		for i := 0; i < m.priorityUploadWorkersPerLane(); i++ {
			go lane.runUploadLoop(ctx, true)
		}
		for i := 0; i < m.uploadWorkersPerLane(); i++ {
			go lane.runUploadLoop(ctx, false)
		}
	}
	priorityWorkers, normalWorkers := m.receiveWorkerCounts()
	for i := 0; i < priorityWorkers; i++ {
		go m.runReceiveWorker(ctx, true)
	}
	for i := 0; i < normalWorkers; i++ {
		go m.runReceiveWorker(ctx, false)
	}
	go m.runCleanupLoop(ctx)
	go m.runReceiveLoop(ctx)
}

func (m *driveMux) openClientStream(ctx context.Context, target string, local net.Conn) error {
	return m.openClientStreamWithInitial(ctx, target, local, nil)
}

// A prepared control request is already available for OPEN. Ordinary sockets
// still get the short first-read window by passing nil.
func (m *driveMux) openClientStreamWithInitial(ctx context.Context, target string, local net.Conn, initial []byte) error {
	if len(initial) > muxInlineFirst {
		return errors.New("prepared mux OPEN data exceeds initial limit")
	}
	streamID, err := randomStreamID()
	if err != nil {
		return err
	}
	started := time.Now()
	if initial == nil {
		initial, err = readInitialClientData(local, muxInlineFirst, initialOpenDataWait)
		if err != nil {
			return err
		}
	}
	stream := m.registerStream(streamID, m.t.ClientID, m.t.RunID, local)
	if err := m.startMetadataCapability(stream.key()); err != nil {
		stream.close()
		return err
	}
	stream.notePriorityPayload(len(initial))
	stream.setObservedTarget(started, target)
	stream.observeOpen(len(initial), 0, nil)
	m.startWriter(stream)
	openAck := newMuxFrameAck()
	openUploadStarted := time.Now()
	if err := m.sendFrame(ctx, muxFrame{Kind: muxFrameOpen, ClientID: stream.clientID, RunID: stream.runID, StreamID: streamID, Payload: encodeMuxOpenPayload(target, initial), Ack: openAck}); err != nil {
		stream.close()
		return err
	}
	select {
	case err := <-openAck.ch:
		if err != nil {
			stream.close()
			return err
		}
	case <-ctx.Done():
		m.cancelClientStream(stream)
		return ctx.Err()
	}
	if openUploadDuration := time.Since(openUploadStarted); m.t.Logger != nil && openUploadDuration >= m.t.slowDriveThreshold() {
		m.t.Logger.Printf("mux open upload slow role=%s stream=%016x target=%s target_id=%s duration=%s", m.role, streamID, muxTargetLogValue(target), targetFingerprint(target), openUploadDuration.Round(time.Millisecond))
	}
	go m.readLoop(ctx, stream)
	select {
	case <-ctx.Done():
		m.cancelClientStream(stream)
		return ctx.Err()
	case <-stream.done:
		return nil
	}
}

func (m *driveMux) openExitStream(ctx context.Context, frame muxFrame) {
	if !m.claimExitOpenFrame(ctx, frame) {
		return
	}
	m.openClaimedExitStream(ctx, frame)
}

func (m *driveMux) claimExitOpenFrame(ctx context.Context, frame muxFrame) bool {
	key := frame.key()
	switch m.claimExitOpen(key) {
	case muxExitOpenAdmitted:
		return true
	case muxExitOpenAtCapacity:
		m.dropPendingFrames(key)
		m.sendRSTWithWait(ctx, key, []byte("exit_stream_capacity"), 0)
		rejected := m.exitOpenCapacityRejected.Add(1)
		if m.t.Logger != nil && rejected&(rejected-1) == 0 {
			m.t.Logger.Printf("mux exit stream capacity limit=%d pending_limit=%d rejected_total=%d", m.exitStreamLimit(), min(muxExitOpenPendingLimit, m.exitStreamLimit()), rejected)
		}
	default:
		if m.t.Logger != nil {
			m.t.Logger.Printf("mux duplicate open ignored stream=%016x client=%s run=%s", frame.StreamID, frame.ClientID, frame.RunID)
		}
	}
	return false
}

func (m *driveMux) openClaimedExitStream(ctx context.Context, frame muxFrame) {
	key := frame.key()
	transferred := false
	defer func() {
		if !transferred {
			m.releaseExitOpenClaim(key)
		}
	}()
	target, initial, err := decodeMuxOpenPayload(frame.Payload)
	if err != nil {
		m.terminalCloseStreamKey(ctx, key, "bad_open", []byte("bad_open"), true)
		return
	}
	dialCtx, cancelDial := context.WithCancel(ctx)
	defer cancelDial()
	m.streamsMu.Lock()
	_, claimed := m.opening[key]
	if !claimed || time.Now().Before(m.closed[key]) {
		m.streamsMu.Unlock()
		return
	}
	m.opening[key] = cancelDial
	m.streamsMu.Unlock()
	releaseDialSlot, err := m.acquireExitOpenDialSlot(dialCtx)
	if err != nil {
		m.terminalCloseStreamKey(ctx, key, "open_canceled", nil, false)
		return
	}
	if dialCtx.Err() != nil || m.isClosedStream(key) {
		releaseDialSlot()
		return
	}
	started := time.Now()
	var remote net.Conn
	func() {
		// Only dialing owns the shared permit. A successful target can stop
		// reading at any time, so its initial write must not block other OPENs.
		defer releaseDialSlot()
		// The in-process DNS and control responders live for the whole stream.
		// Only the external handshake is tied to the pending OPEN.
		if isPreviewDNSReservedTarget(target) {
			remote, err = m.exitDNS.openExit(ctx, target)
		} else if target == exitProbeTarget {
			if m.t.udpPreview == nil {
				remote, err = newExitProbeConnection(m.t.Secret)
			} else {
				remote, err = newExitControlConnection(m.t.Secret, func(conn net.Conn, challenge [exitProbeNonceBytes]byte) {
					m.t.udpPreview.serveExit(ctx, key, conn, challenge)
				})
				if err == nil && m.t.udpPreview.sharedUDP {
					remote = pilotSharedControlConn{remote}
				}
			}
		} else if m.dialExit != nil {
			remote, err = m.dialExit(dialCtx, target)
		} else {
			remote, err = m.t.dialExitTarget(dialCtx, target)
		}
	}()
	if dialCtx.Err() != nil {
		if remote != nil {
			_ = remote.Close()
		}
		return
	}
	dialDuration := time.Since(started)
	if m.t.Logger != nil {
		if err != nil || dialDuration >= time.Second {
			m.t.Logger.Printf("exit dial target=%s proxy=%s duration=%s error=%s", targetFingerprint(target), OutboundProxyMode(m.t.ExitProxy), dialDuration.Round(time.Millisecond), errorSummary(err))
		}
		if m.t.Observe {
			m.t.Logger.Printf("mux stream exit_open role=%s stream=%016x target=%s target_id=%s initial_bytes=%d dial_duration=%s error=%s", m.role, frame.StreamID, muxTargetLogValue(target), targetFingerprint(target), len(initial), dialDuration.Round(time.Millisecond), errorSummary(err))
		}
	}
	if err != nil {
		m.terminalCloseStreamKey(ctx, key, "dial_failed", []byte(sanitizeTransportErrorText(err.Error())), true)
		return
	}
	if m.isClosedStream(key) {
		_ = remote.Close()
		m.terminalCloseStreamKey(ctx, key, "closed_before_open", nil, false)
		return
	}
	stream, ok := m.registerStreamIfOpen(frame.StreamID, frame.ClientID, frame.RunID, remote)
	if !ok {
		_ = remote.Close()
		m.terminalCloseStreamKey(ctx, key, "open_rejected", nil, false)
		return
	}
	transferred = true
	stream.setObservedTarget(started, target)
	m.startWriter(stream)
	if len(initial) > 0 {
		if err := writeExitOpenInitial(ctx, remote, initial, muxExitInitialWriteTimeout); err != nil {
			m.terminalCloseStreamKey(ctx, key, "initial_write_failed", []byte(sanitizeTransportErrorText(err.Error())), true)
			return
		}
	}
	m.flushPendingFrames(ctx, stream)
	go m.readLoop(ctx, stream)
}

func writeExitOpenInitial(ctx context.Context, remote net.Conn, initial []byte, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := remote.SetWriteDeadline(deadline); err != nil {
		return err
	}
	writeErr := writeAll(remote, initial)
	resetErr := remote.SetWriteDeadline(time.Time{})
	return errors.Join(writeErr, resetErr)
}

func (m *driveMux) acquireExitOpenDialSlot(ctx context.Context) (func(), error) {
	if m == nil || m.exitOpenSlots == nil {
		return func() {}, nil
	}
	select {
	case m.exitOpenSlots <- struct{}{}:
		return func() { <-m.exitOpenSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type muxExitOpenAdmission uint8

const (
	muxExitOpenIgnored muxExitOpenAdmission = iota
	muxExitOpenAdmitted
	muxExitOpenAtCapacity
)

func (m *driveMux) exitStreamLimit() int {
	if m.t != nil && m.t.ExitMaxStreams > 0 {
		return m.t.ExitMaxStreams
	}
	return defaultExitStreamLimit
}

func (m *driveMux) claimExitOpen(key muxStreamKey) muxExitOpenAdmission {
	now := time.Now()
	m.streamsMu.Lock()
	defer m.streamsMu.Unlock()
	if m.streams == nil {
		m.streams = map[muxStreamKey]*muxStream{}
	}
	if m.opening == nil {
		m.opening = map[muxStreamKey]context.CancelFunc{}
	}
	if m.closed == nil {
		m.closed = map[muxStreamKey]time.Time{}
	}
	if _, ok := m.streams[key]; ok {
		return muxExitOpenIgnored
	}
	if _, ok := m.opening[key]; ok {
		return muxExitOpenIgnored
	}
	if now.Before(m.closedOverflowUntil) {
		return muxExitOpenIgnored
	}
	if until, ok := m.closed[key]; ok {
		if now.Before(until) {
			return muxExitOpenIgnored
		}
		delete(m.closed, key)
	}
	if len(m.opening) >= muxExitOpenPendingLimit || len(m.streams)+len(m.opening) >= m.exitStreamLimit() {
		m.rememberClosedStreamLocked(key, now)
		return muxExitOpenAtCapacity
	}
	m.opening[key] = nil
	return muxExitOpenAdmitted
}

func (m *driveMux) releaseExitOpenClaim(key muxStreamKey) {
	m.streamsMu.Lock()
	defer m.streamsMu.Unlock()
	delete(m.opening, key)
}

func (m *driveMux) isOpeningStream(key muxStreamKey) bool {
	m.streamsMu.Lock()
	defer m.streamsMu.Unlock()
	if m.opening == nil {
		return false
	}
	_, ok := m.opening[key]
	return ok
}

func (m *driveMux) rememberClosedStream(key muxStreamKey) {
	m.streamsMu.Lock()
	m.rememberClosedStreamLocked(key, time.Now())
	cancel := m.opening[key]
	m.streamsMu.Unlock()
	// The worker releases admission once the interrupted dial actually exits.
	if cancel != nil {
		cancel()
	}
}

func (m *driveMux) terminalCloseStreamKey(ctx context.Context, key muxStreamKey, reason string, rstPayload []byte, sendRST bool) {
	if m == nil {
		return
	}
	if m.t != nil && m.t.Logger != nil && reason != "" {
		m.t.Logger.Printf("mux terminal close role=%s stream=%016x reason=%s", m.role, key.StreamID, reason)
	}
	m.rememberClosedStream(key)
	m.dropMetadataCapability(key)
	m.dropPendingFrames(key)
	m.dropQueuedNormalMuxObjects(key)
	if stream := m.streamByKey(key); stream != nil {
		stream.close()
	}
	if sendRST {
		m.sendRSTBestEffort(ctx, key, rstPayload)
	}
}

func (m *driveMux) registerStream(id uint64, clientID, runID string, conn net.Conn) *muxStream {
	stream, _ := m.registerStreamInternal(id, clientID, runID, conn, false)
	return stream
}

func (m *driveMux) registerStreamIfOpen(id uint64, clientID, runID string, conn net.Conn) (*muxStream, bool) {
	return m.registerStreamInternal(id, clientID, runID, conn, true)
}

func (m *driveMux) registerStreamInternal(id uint64, clientID, runID string, conn net.Conn, rejectClosed bool) (*muxStream, bool) {
	sendContext, cancelSend := context.WithCancel(context.Background())
	stream := &muxStream{
		id:           id,
		clientID:     clientID,
		runID:        runID,
		mux:          m,
		conn:         conn,
		inbound:      make(chan []byte, muxStreamInbound),
		deferredWake: make(chan struct{}, 1),
		done:         make(chan struct{}),
		recvExpected: 1,
		recvPending:  map[uint64]muxFrame{},
		sendContext:  sendContext,
		cancelSend:   cancelSend,
	}
	stream.ready.Store(!rejectClosed)
	m.streamsMu.Lock()
	if m.streams == nil {
		m.streams = map[muxStreamKey]*muxStream{}
	}
	key := stream.key()
	if rejectClosed {
		now := time.Now()
		_, hasClaim := m.opening[key]
		if !hasClaim || now.Before(m.closedOverflowUntil) {
			m.streamsMu.Unlock()
			cancelSend()
			return nil, false
		}
		if until, ok := m.closed[key]; ok {
			if now.Before(until) {
				m.streamsMu.Unlock()
				cancelSend()
				return nil, false
			}
			delete(m.closed, key)
		}
		delete(m.opening, key)
	}
	m.active.Add(1)
	m.t.activeStreams.Add(1)
	m.streams[key] = stream
	m.streamsMu.Unlock()
	return stream, true
}

func (s *muxStream) key() muxStreamKey {
	return muxStreamKey{ClientID: s.clientID, RunID: s.runID, StreamID: s.id}
}

func (f muxFrame) key() muxStreamKey {
	return muxStreamKey{ClientID: f.ClientID, RunID: f.RunID, StreamID: f.StreamID}
}

func (m *driveMux) unregisterStream(stream *muxStream) {
	m.streamsMu.Lock()
	key := stream.key()
	if m.streams[key] == stream {
		delete(m.streams, key)
		m.rememberClosedStreamLocked(key, time.Now())
	}
	m.streamsMu.Unlock()
	m.dropMetadataCapability(key)
	m.dropPendingFrames(key)
	m.dropQueuedNormalMuxObjects(key)
	remaining := m.active.Add(-1)
	m.t.activeStreams.Add(-1)
	if m.role == "client" && remaining == 0 {
		// One delayed list removes late reply objects after the final stream
		// closes without keeping every idle client on a polling timer.
		m.clientFinalDrainAt.Store(time.Now().Add(muxClientFinalDrainDelay).UnixNano())
		m.wakeReceiver()
	}
}

func (m *driveMux) dropQueuedNormalMuxObjects(key muxStreamKey) {
	m.recvNormalMu.Lock()
	metas := m.removeQueuedNormalMuxObjectsLocked(key)
	m.recvNormalMu.Unlock()
	m.discardQueuedMuxObjects(metas)
}

func (m *driveMux) removeQueuedNormalMuxObjectsLocked(key muxStreamKey) []muxObjectMeta {
	metas := append([]muxObjectMeta(nil), m.recvNormalFlows[key]...)
	for _, meta := range metas {
		m.removeNormalReceiveQueuedLocked(key, meta)
	}
	delete(m.recvNormalFlows, key)
	if m.recvNormalActive[key] == 0 {
		delete(m.recvNormalActive, key)
		delete(m.recvNormalActiveBytes, key)
	}
	delete(m.recvNormalSent, key)
	delete(m.recvGaps, key)
	return metas
}

func (m *driveMux) discardQueuedMuxObjects(metas []muxObjectMeta) {
	for _, meta := range metas {
		m.discardQueuedMuxObject(meta)
	}
}

func (m *driveMux) discardQueuedMuxObject(meta muxObjectMeta) {
	if meta.Name == "" {
		return
	}
	m.markSeen(meta.Name)
	m.enqueueCleanup(cleanupTask{name: meta.Name, id: meta.ID})
}

func (m *driveMux) rememberClosedStreamLocked(key muxStreamKey, now time.Time) {
	if m.closed == nil {
		m.closed = map[muxStreamKey]time.Time{}
	}
	if len(m.closed) >= muxClosedStreamLimit && (m.closedLastPrune.IsZero() || now.Sub(m.closedLastPrune) >= time.Second) {
		for old, until := range m.closed {
			if !now.Before(until) {
				delete(m.closed, old)
			}
		}
		m.closedLastPrune = now
	}
	_, exists := m.closed[key]
	for len(m.closed) > muxClosedStreamLimit || (!exists && len(m.closed) >= muxClosedStreamLimit) {
		for old, until := range m.closed {
			delete(m.closed, old)
			if old == key {
				exists = false
			}
			if now.Before(until) {
				// A hard cap cannot retain every live tombstone during an
				// extreme close burst. Reject new OPENs until every
				// evicted tombstone would have expired.
				fence := now.Add(muxClosedStreamTTL)
				if until.After(fence) {
					fence = until
				}
				if fence.After(m.closedOverflowUntil) {
					m.closedOverflowUntil = fence
				}
			}
			break
		}
	}
	m.closed[key] = now.Add(muxClosedStreamTTL)
}

func (m *driveMux) isClosedStream(key muxStreamKey) bool {
	now := time.Now()
	m.streamsMu.Lock()
	defer m.streamsMu.Unlock()
	if until, ok := m.closed[key]; ok {
		if now.Before(until) {
			return true
		}
		delete(m.closed, key)
	}
	if now.Before(m.closedOverflowUntil) {
		if _, active := m.streams[key]; !active {
			if _, opening := m.opening[key]; !opening {
				return true
			}
		}
	}
	return false
}

func (m *driveMux) uploadWorkersPerLane() int {
	if len(m.lanes) == 0 {
		return 1
	}
	workers := m.t.uploadWorkerCount()
	perLane := (workers + len(m.lanes) - 1) / len(m.lanes)
	if perLane < 1 {
		return 1
	}
	if perLane > 16 {
		return 16
	}
	return perLane
}

func (m *driveMux) priorityUploadWorkersPerLane() int {
	if len(m.lanes) == 0 {
		return 1
	}
	workers := m.t.uploadWorkerCount()
	perLane := (workers + len(m.lanes) - 1) / len(m.lanes)
	switch {
	case perLane >= 8:
		return 2
	case perLane >= 4:
		return 2
	case perLane >= 2:
		return 1
	default:
		return 1
	}
}

func (m *driveMux) stream(frame muxFrame) *muxStream {
	return m.streamByKey(frame.key())
}

func (m *driveMux) streamByKey(key muxStreamKey) *muxStream {
	m.streamsMu.Lock()
	defer m.streamsMu.Unlock()
	return m.streams[key]
}

func (m *driveMux) closeAll() {
	m.streamsMu.Lock()
	streams := make([]*muxStream, 0, len(m.streams))
	for _, stream := range m.streams {
		streams = append(streams, stream)
	}
	m.streamsMu.Unlock()
	for _, stream := range streams {
		stream.close()
	}
}

func (m *driveMux) readLoop(ctx context.Context, stream *muxStream) {
	buffer := newMuxSocketReadBuffer(m)
	defer buffer.close()
	for {
		var data []byte
		var err error
		if m.t.SparsePriority || m.t.InteractionEpoch {
			data, err = buffer.read(stream.conn, stream.bulkSendCoalescing)
		} else {
			bulk := stream.bulkSendCoalescing()
			data, err = buffer.read(stream.conn, func() bool { return bulk })
		}
		if len(data) > 0 {
			if sendErr := m.sendDataPayload(ctx, stream, data); sendErr != nil {
				if m.role == "client" && ctx.Err() != nil {
					m.cancelClientStream(stream)
				} else if m.role == "client" && stream.close() {
					m.sendRSTBestEffort(context.Background(), stream.key(), []byte("client_send_failed"))
				} else {
					stream.close()
				}
				return
			}
			stream.noteSentPayloadBytes(len(data))
			stream.observeFirstSend(len(data))
			buffer.demoteAfterSend(len(data))
		}
		if err == nil {
			continue
		}
		if err == io.EOF || strings.Contains(strings.ToLower(err.Error()), "use of closed network connection") {
			if m.role == "client" && ctx.Err() != nil {
				m.cancelClientStream(stream)
				return
			}
			if sendErr := m.sendFrame(ctx, muxFrame{Kind: muxFrameFIN, ClientID: stream.clientID, RunID: stream.runID, StreamID: stream.id, Seq: stream.nextSendSeq(), Priority: stream.claimPriorityFIN(), sendContext: stream.sendContext}); sendErr != nil && m.role == "client" && ctx.Err() != nil {
				m.cancelClientStream(stream)
				return
			}
			stream.markLocalReadDone()
			return
		}
		if m.role == "client" {
			if stream.close() {
				m.sendRSTBestEffort(context.Background(), stream.key(), []byte(sanitizeTransportErrorText(err.Error())))
			}
			return
		}
		_ = m.sendFrame(ctx, muxFrame{Kind: muxFrameRST, ClientID: stream.clientID, RunID: stream.runID, StreamID: stream.id, Payload: []byte(sanitizeTransportErrorText(err.Error()))})
		stream.close()
		return
	}
}

func (m *driveMux) cancelClientStream(stream *muxStream) {
	if stream != nil && stream.close() {
		// The request context has already ended, while a shared client mux can
		// still upload a reset for the exit's otherwise orphaned TCP socket.
		m.sendRSTBestEffort(context.Background(), stream.key(), []byte("client_canceled"))
	}
}

func (m *driveMux) sendDataPayload(ctx context.Context, stream *muxStream, payload []byte) error {
	for len(payload) > 0 {
		if stream.sendContext != nil && stream.sendContext.Err() != nil {
			return stream.sendContext.Err()
		}
		seq := stream.nextSendSeq()
		chunkSize := len(payload)
		if maxPayload := m.normalFramePayloadBytes(); chunkSize > maxPayload {
			chunkSize = maxPayload
		}
		chunk := append([]byte(nil), payload[:chunkSize]...)
		priority := stream.claimPriorityPayload(len(chunk))
		frame := muxFrame{Kind: muxFrameData, ClientID: stream.clientID, RunID: stream.runID, StreamID: stream.id, Seq: seq, Payload: chunk, Priority: priority, sendContext: stream.sendContext}
		if !priority && (m.t.SparsePriority || m.t.InteractionEpoch) {
			stream.normalPending.Add(1)
			frame.normalOwner = stream
		}
		if err := m.sendFrame(ctx, frame); err != nil {
			if frame.normalOwner != nil {
				frame.normalOwner.normalPending.Add(-1)
			}
			return err
		}
		payload = payload[chunkSize:]
	}
	return nil
}

func (s *muxStream) notePriorityPayload(n int) {
	if s == nil || n <= 0 {
		return
	}
	s.sendClassMu.Lock()
	defer s.sendClassMu.Unlock()
	s.lastPayloadAt = time.Now()
	s.prioritySent += int64(n)
	if s.prioritySent > muxPriorityStreamBytes {
		s.priorityDemoted = true
	}
}

func (s *muxStream) claimPriorityPayload(n int) bool {
	return s.claimPriorityPayloadAt(n, time.Now())
}

func (s *muxStream) claimPriorityPayloadAt(n int, now time.Time) bool {
	if s == nil || n <= 0 {
		return false
	}
	s.sendClassMu.Lock()
	defer s.sendClassMu.Unlock()
	previous := s.lastPayloadAt
	s.lastPayloadAt = now
	if n > muxPriorityStreamBytes || (!s.priorityDemoted && s.prioritySent+int64(n) > muxPriorityStreamBytes) {
		s.priorityDemoted = true
		s.interactionUntil = time.Time{}
		return false
	}
	if s.priorityDemoted {
		if s.mux != nil && s.mux.t != nil && s.mux.t.InteractionEpoch {
			return s.claimInteractionPriorityLocked(n, now, previous)
		}
		if s.mux == nil || s.mux.t == nil || !s.mux.t.SparsePriority ||
			n > muxSparsePriorityMaxPayload || previous.IsZero() || now.Sub(previous) < muxSparsePriorityIdleGap ||
			(!s.lastSparseAt.IsZero() && now.Sub(s.lastSparseAt) < muxSparsePriorityMinInterval) ||
			s.normalPending.Load() != 0 || !s.mux.claimSparsePriorityAt(now) {
			return false
		}
		s.lastSparseAt = now
		return true
	}
	s.prioritySent += int64(n)
	return true
}

// The caller holds sendClassMu. A quiet stream may send a bounded burst of
// small messages, while the existing global token budget caps object churn.
func (s *muxStream) claimInteractionPriorityLocked(n int, now, previous time.Time) bool {
	if s.normalPending.Load() != 0 {
		return false
	}
	if s.interactionUntil.IsZero() || !now.Before(s.interactionUntil) {
		if previous.IsZero() || now.Sub(previous) < muxSparsePriorityIdleGap {
			return false
		}
		// Ending an active epoch does not reset its six-second byte budget.
		if s.interactionBudgetUntil.IsZero() || !now.Before(s.interactionBudgetUntil) {
			s.interactionBudgetUntil = now.Add(muxInteractionEpochDuration)
			s.interactionBytes = 0
		} else if s.interactionBytes >= muxInteractionEpochBytes {
			return false
		}
		s.interactionUntil = s.interactionBudgetUntil
	}
	if n > muxSparsePriorityMaxPayload || s.interactionBytes+n > muxInteractionEpochBytes {
		s.interactionUntil = time.Time{}
		return false
	}
	if !s.lastInteractionAt.IsZero() && now.Sub(s.lastInteractionAt) < muxInteractionEpochMinInterval {
		return false
	}
	if !s.mux.claimInteractionPriorityAt(s, now) {
		return false
	}
	s.interactionBytes += n
	s.lastInteractionAt = now
	return true
}

func (m *driveMux) claimSparsePriorityAt(now time.Time) bool {
	m.sparsePriorityMu.Lock()
	defer m.sparsePriorityMu.Unlock()
	m.refillSparsePriorityLocked(now)
	if m.sparsePriorityTokens == 0 {
		return false
	}
	m.sparsePriorityTokens--
	return true
}

func (m *driveMux) refillSparsePriorityLocked(now time.Time) {
	if m.sparsePriorityAt.IsZero() {
		m.sparsePriorityAt = now
		m.sparsePriorityTokens = muxSparsePriorityGlobalBurst
	}
	if elapsed := now.Sub(m.sparsePriorityAt); elapsed >= muxSparsePriorityGlobalRefill {
		refills := elapsed / muxSparsePriorityGlobalRefill
		if refills >= muxSparsePriorityGlobalBurst {
			m.sparsePriorityTokens = muxSparsePriorityGlobalBurst
			m.sparsePriorityAt = now
		} else {
			m.sparsePriorityTokens = min(muxSparsePriorityGlobalBurst, m.sparsePriorityTokens+int(refills))
			m.sparsePriorityAt = m.sparsePriorityAt.Add(refills * muxSparsePriorityGlobalRefill)
		}
	}
}

func (m *driveMux) claimInteractionPriorityAt(stream *muxStream, now time.Time) bool {
	if stream == nil {
		return false
	}
	m.sparsePriorityMu.Lock()
	defer m.sparsePriorityMu.Unlock()
	m.refillSparsePriorityLocked(now)
	if m.interactionWaiters == nil {
		m.interactionWaiters = list.New()
		m.interactionWaitIndex = make(map[*muxStream]*list.Element)
	}
	for front := m.interactionWaiters.Front(); front != nil; front = m.interactionWaiters.Front() {
		waiter := front.Value.(muxInteractionWaiter)
		if now.Sub(waiter.lastSeen) <= muxInteractionWaitTTL {
			break
		}
		m.interactionWaiters.Remove(front)
		delete(m.interactionWaitIndex, waiter.stream)
	}
	if element := m.interactionWaitIndex[stream]; element != nil {
		waiter := element.Value.(muxInteractionWaiter)
		waiter.lastSeen = now
		if waiter.attempts < 2 {
			waiter.attempts++
		}
		element.Value = waiter
	} else {
		m.interactionWaitIndex[stream] = m.interactionWaiters.PushBack(muxInteractionWaiter{stream: stream, lastSeen: now, attempts: 1})
		if m.interactionWaiters.Len() > muxInteractionWaiterMax {
			oldest := m.interactionWaiters.Front()
			m.interactionWaiters.Remove(oldest)
			delete(m.interactionWaitIndex, oldest.Value.(muxInteractionWaiter).stream)
		}
	}
	front := m.interactionWaiters.Front()
	if front == nil || m.sparsePriorityTokens == 0 {
		return false
	}
	if first := front.Value.(muxInteractionWaiter); first.stream != stream {
		// A rejected payload has already gone to the normal lane. Do not let
		// one-shot or stopped waiters strand a refilled priority token.
		stale := now.Sub(first.lastSeen) > 2*muxSparsePriorityGlobalRefill
		recentGrant := !stream.lastInteractionAt.IsZero() && !now.Before(stream.lastInteractionAt) &&
			now.Sub(stream.lastInteractionAt) <= muxInteractionWaitTTL
		if !stale && (first.attempts > 1 || recentGrant) {
			return false
		}
	}
	element := m.interactionWaitIndex[stream]
	if element == nil {
		return false
	}
	m.sparsePriorityTokens--
	m.interactionWaiters.Remove(element)
	delete(m.interactionWaitIndex, stream)
	return true
}

func (m *driveMux) dropInteractionWaiter(stream *muxStream) {
	if m == nil || m.t == nil || !m.t.InteractionEpoch || stream == nil {
		return
	}
	m.sparsePriorityMu.Lock()
	if element := m.interactionWaitIndex[stream]; element != nil {
		m.interactionWaiters.Remove(element)
		delete(m.interactionWaitIndex, stream)
	}
	m.sparsePriorityMu.Unlock()
}

func (s *muxStream) claimPriorityFIN() bool {
	if s == nil {
		return false
	}
	s.sendClassMu.Lock()
	defer s.sendClassMu.Unlock()
	return !s.priorityDemoted && s.prioritySent <= muxPriorityStreamBytes
}

func (s *muxStream) nextSendSeq() uint64 {
	return s.sendSeq.Add(1)
}

func (s *muxStream) noteSentPayloadBytes(n int) {
	if n > 0 {
		s.sendPayloadBytes.Add(int64(n))
	}
}

func (s *muxStream) noteRecvPayloadBytes(n int) {
	if n > 0 {
		s.recvPayloadBytes.Add(int64(n))
	}
}

func (s *muxStream) noteFirstRecvPayload(n int) {
	s.noteRecvPayloadBytes(n)
	s.observeFirstRecv(n)
}

func (s *muxStream) bulkSendCoalescing() bool {
	return s.bulkSendCoalescingAt(time.Now())
}

func (s *muxStream) bulkSendCoalescingAt(now time.Time) bool {
	if s.sendPayloadBytes.Load() < bulkStreamCoalesceAfter {
		return false
	}
	if s.mux != nil && s.mux.t != nil && (s.mux.t.SparsePriority || s.mux.t.InteractionEpoch) && s.normalPending.Load() == 0 {
		s.sendClassMu.Lock()
		last := s.lastPayloadAt
		s.sendClassMu.Unlock()
		if !last.IsZero() && now.Sub(last) >= muxSparsePriorityIdleGap {
			return false
		}
	}
	return true
}

func (m *driveMux) startWriter(stream *muxStream) {
	go func() {
		for {
			data, ok := stream.nextInbound()
			if !ok {
				return
			}
			if data == nil {
				stream.markRemoteReadDone()
				return
			}
			stream.noteFirstRecvPayload(len(data))
			if err := writeAll(stream.conn, data); err != nil {
				stream.close()
				m.sendRSTBestEffort(context.Background(), stream.key(), []byte(sanitizeTransportErrorText(err.Error())))
				return
			}
			signalCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			m.signalNormalMuxObjectIfReady(signalCtx, stream.key())
			cancel()
		}
	}()
}

// nextInbound is the sole consumer. Both its queue decision and acceptFrame's
// send/defer decision use deliverMu, so a later frame cannot pass an earlier
// deferred frame even when the channel becomes writable concurrently.
func (s *muxStream) nextInbound() ([]byte, bool) {
	for {
		s.deliverMu.Lock()
		select {
		case <-s.done:
			s.deliverMu.Unlock()
			return nil, false
		default:
		}
		select {
		case data := <-s.inbound:
			if s.mux != nil {
				s.mux.releaseInboundBudget(s, len(data))
			}
			select {
			case <-s.done:
				s.deliverMu.Unlock()
				return nil, false
			default:
			}
			s.deliverMu.Unlock()
			return data, true
		default:
		}
		if len(s.deferredInbound) != 0 {
			data := s.deferredInbound[0]
			s.deferredInbound[0] = nil
			s.deferredInbound = s.deferredInbound[1:]
			if len(s.deferredInbound) == 0 {
				s.deferredInbound = nil
			}
			s.deferredInboundBytes -= len(data)
			s.deferredInboundCount.Add(-1)
			if s.mux != nil {
				s.mux.releaseDeferredBudget(s, len(data))
			}
			s.deliverMu.Unlock()
			return data, true
		}
		if s.recvWriterBacklog.Load() {
			s.mu.Lock()
			frame, ok := s.recvPending[s.recvExpected]
			if ok {
				s.takeReceivedFrameLocked(frame, true)
			} else {
				s.recvWriterBacklog.Store(false)
			}
			s.mu.Unlock()
			s.deliverMu.Unlock()
			if ok {
				return receivedFrameData(frame), true
			}
			continue
		}
		s.deliverMu.Unlock()
		select {
		case <-s.done:
			return nil, false
		case data := <-s.inbound:
			s.deliverMu.Lock()
			if s.mux != nil {
				s.mux.releaseInboundBudget(s, len(data))
			}
			select {
			case <-s.done:
				s.deliverMu.Unlock()
				return nil, false
			default:
			}
			s.deliverMu.Unlock()
			return data, true
		case <-s.deferredWake:
		}
	}
}

func (s *muxStream) markLocalReadDone() {
	s.mu.Lock()
	s.localReadDone = true
	shouldClose := s.remoteReadDone
	s.mu.Unlock()
	if shouldClose {
		s.closeWithSendAbort(false)
	}
}

func (s *muxStream) markRemoteReadDone() {
	if halfCloser, ok := s.conn.(interface{ CloseWrite() error }); ok {
		_ = halfCloser.CloseWrite()
	}
	s.mu.Lock()
	s.remoteReadDone = true
	shouldClose := s.localReadDone
	s.mu.Unlock()
	if shouldClose {
		s.closeWithSendAbort(false)
	}
}

func (s *muxStream) close() bool {
	return s.closeWithSendAbort(true)
}

func (s *muxStream) closeWithSendAbort(abort bool) bool {
	closed := false
	s.once.Do(func() {
		closed = true
		if abort && s.cancelSend != nil {
			s.cancelSend()
			if s.mux != nil {
				s.mux.dropOutboundNormalFrames(s.key())
			}
		}
		if s.conn != nil {
			_ = s.conn.Close()
		}
		if s.mux != nil {
			s.mux.dropInteractionWaiter(s)
		}
		close(s.done)
		s.deliverMu.Lock()
		for {
			select {
			case <-s.inbound:
			default:
				goto drainedInbound
			}
		}
	drainedInbound:
		if s.mux != nil {
			s.mux.releaseAllInboundBudget(s)
		}
		s.deferredInbound = nil
		s.deferredInboundBytes = 0
		s.deferredInboundCount.Store(0)
		if s.mux != nil {
			s.mux.releaseAllDeferredBudget(s)
		}
		s.mu.Lock()
		s.clearReceivedFramesLocked()
		s.mu.Unlock()
		s.deliverMu.Unlock()
		s.observeClose()
		if s.mux != nil {
			s.mux.unregisterStream(s)
		}
	})
	return closed
}

func (s *muxStream) setObservedTarget(openedAt time.Time, target string) {
	s.observeMu.Lock()
	defer s.observeMu.Unlock()
	s.openedAt = openedAt
	s.targetLog = muxTargetLogValue(target)
	s.targetID = targetFingerprint(target)
}

func (s *muxStream) observeOpen(initialBytes int, dialDuration time.Duration, dialErr error) {
	openedAt, target, targetID, ok := s.observeSnapshot()
	if !ok {
		return
	}
	_ = openedAt
	s.mux.t.Logger.Printf("mux stream open role=%s stream=%016x target=%s target_id=%s initial_bytes=%d dial_duration=%s error=%s", s.mux.role, s.id, target, targetID, initialBytes, dialDuration.Round(time.Millisecond), errorSummary(dialErr))
}

func (s *muxStream) observeFirstSend(bytes int) {
	openedAt, target, targetID, ok := s.observeSnapshot()
	if !ok || !s.firstSendLogged.CompareAndSwap(false, true) {
		return
	}
	s.mux.t.Logger.Printf("mux stream first_send role=%s stream=%016x target=%s target_id=%s duration=%s bytes=%d", s.mux.role, s.id, target, targetID, time.Since(openedAt).Round(time.Millisecond), bytes)
}

func (s *muxStream) observeFirstRecv(bytes int) {
	openedAt, target, targetID, ok := s.observeSnapshot()
	if !ok || !s.firstRecvLogged.CompareAndSwap(false, true) {
		return
	}
	s.mux.t.Logger.Printf("mux stream first_recv role=%s stream=%016x target=%s target_id=%s duration=%s bytes=%d", s.mux.role, s.id, target, targetID, time.Since(openedAt).Round(time.Millisecond), bytes)
}

func (s *muxStream) observeClose() {
	openedAt, target, targetID, ok := s.observeSnapshot()
	if !ok {
		return
	}
	s.mux.t.Logger.Printf("mux stream close role=%s stream=%016x target=%s target_id=%s duration=%s up_bytes=%d down_bytes=%d", s.mux.role, s.id, target, targetID, time.Since(openedAt).Round(time.Millisecond), s.sendPayloadBytes.Load(), s.recvPayloadBytes.Load())
}

func (s *muxStream) observeSnapshot() (time.Time, string, string, bool) {
	if s == nil || s.mux == nil || s.mux.t == nil || !s.mux.t.Observe || s.mux.t.Logger == nil {
		return time.Time{}, "", "", false
	}
	s.observeMu.RLock()
	defer s.observeMu.RUnlock()
	return s.openedAt, s.targetLog, s.targetID, !s.openedAt.IsZero() && s.targetLog != ""
}

func (m *driveMux) streamObserveTarget(key muxStreamKey) (string, string) {
	if m == nil {
		return "unknown", "unknown"
	}
	m.streamsMu.Lock()
	stream := m.streams[key]
	m.streamsMu.Unlock()
	if stream == nil {
		return "unknown", "unknown"
	}
	stream.observeMu.RLock()
	defer stream.observeMu.RUnlock()
	if stream.targetLog == "" {
		return "unknown", "unknown"
	}
	return stream.targetLog, stream.targetID
}

func muxFrameQueueDelay(frame muxFrame) time.Duration {
	return muxFrameQueueDelayAt(frame, time.Now())
}

func muxFrameQueueDelayAt(frame muxFrame, now time.Time) time.Duration {
	if frame.EnqueuedAt.IsZero() {
		return 0
	}
	return now.Sub(frame.EnqueuedAt).Round(time.Millisecond)
}

func muxFrameTotalDelayAt(frame muxFrame, now time.Time, fallbackStart time.Time) time.Duration {
	if !frame.EnqueuedAt.IsZero() {
		return now.Sub(frame.EnqueuedAt).Round(time.Millisecond)
	}
	if !fallbackStart.IsZero() {
		return now.Sub(fallbackStart).Round(time.Millisecond)
	}
	return 0
}

func muxTargetLogValue(target string) string {
	target = strings.TrimSpace(target)
	target = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, target)
	if len(target) > 200 {
		return target[:200]
	}
	if target == "" {
		return "unknown"
	}
	return target
}

func (m *driveMux) sendRSTBestEffort(ctx context.Context, key muxStreamKey, payload []byte) {
	m.sendRSTWithWait(ctx, key, payload, 50*time.Millisecond)
}

func (m *driveMux) sendRSTWithWait(ctx context.Context, key muxStreamKey, payload []byte, wait time.Duration) {
	if m == nil || len(m.lanes) == 0 {
		return
	}
	if len(payload) == 0 {
		payload = []byte("rst")
	}
	frame := m.normalizeFrameNamespace(muxFrame{Kind: muxFrameRST, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Payload: payload, EnqueuedAt: time.Now()})
	if frame.ClientID == "" || frame.RunID == "" {
		return
	}
	lane := m.lanes[m.frameLane(frame)]
	if lane == nil {
		return
	}
	if wait == 0 {
		select {
		case lane.urgent <- frame:
			if m.t != nil {
				m.t.markActivity()
			}
		default:
		}
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case lane.urgent <- frame:
		if m.t != nil {
			m.t.markActivity()
		}
	case <-ctx.Done():
	case <-timer.C:
		if m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux rst drop role=%s stream=%016x reason=urgent_queue_full", m.role, key.StreamID)
		}
	}
}

func (m *driveMux) sendFrame(ctx context.Context, frame muxFrame) error {
	if len(m.lanes) == 0 {
		return errors.New("mux has no lanes")
	}
	frame = m.normalizeFrameNamespace(frame)
	if frame.ClientID == "" || frame.RunID == "" {
		return errors.New("mux frame client id and run id are required")
	}
	if frame.EnqueuedAt.IsZero() {
		frame.EnqueuedAt = time.Now()
	}
	lane := m.lanes[m.frameLane(frame)]
	priority := muxPriorityFrame(frame)
	if priority {
		if frame.sendContext != nil && frame.sendContext.Err() != nil {
			return frame.sendContext.Err()
		}
		select {
		case lane.urgent <- frame:
			m.t.markActivity()
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-muxFrameSendDone(frame):
			return context.Canceled
		}
	}
	if frame.sendContext == nil {
		if stream := m.stream(frame); stream != nil {
			frame.sendContext = stream.sendContext
		}
	}
	if err := lane.enqueueNormalFrame(ctx, frame); err != nil {
		return err
	}
	m.t.markActivity()
	return nil
}

func (l *muxLane) enqueueNormalFrame(ctx context.Context, frame muxFrame) error {
	started := time.Now()
	loggedWait := false
	key := frame.key()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		l.normalMu.Lock()
		if frame.sendContext != nil && frame.sendContext.Err() != nil {
			l.normalMu.Unlock()
			return frame.sendContext.Err()
		}
		streamLen := len(l.normalQueues[key])
		frameBytes := encodedMuxFrameSize(frame)
		streamBytes := l.normalQueueBytes[key]
		queueLimit := muxNormalFrameQueue
		if streamLen == 0 && !l.normalQueuedStreams[key] {
			queueLimit = muxNormalFrameQueueHard
		}
		if l.normalQueuedFrames < queueLimit &&
			l.normalQueuedBytes+frameBytes <= muxNormalLaneQueueBytes &&
			streamLen < muxNormalStreamQueue &&
			streamBytes+frameBytes <= muxNormalStreamQueueBytes {
			if streamLen == 0 && !l.normalQueuedStreams[key] {
				l.normalOrder = append(l.normalOrder, key)
				l.normalQueuedStreams[key] = true
				l.normalQueueFirstAt[key] = time.Now()
			}
			l.normalQueues[key] = append(l.normalQueues[key], frame)
			l.normalQueueBytes[key] = streamBytes + frameBytes
			l.normalQueuedFrames++
			l.normalQueuedBytes += frameBytes
			totalQueued := l.normalQueuedFrames
			totalQueuedBytes := l.normalQueuedBytes
			streamQueuedBytes := streamBytes + frameBytes
			l.normalMu.Unlock()
			l.signalNormalFrames()
			if waited := time.Since(started); waited >= 250*time.Millisecond && l.mux.t.Logger != nil {
				l.mux.t.Logger.Printf("mux enqueue slow role=%s stream=%016x kind=%d frame_seq=%d priority=false lane=%d wait=%s normal_q=%d normal_q_bytes=%d stream_q=%d stream_q_bytes=%d", l.mux.role, frame.StreamID, frame.Kind, frame.Seq, l.idx, waited.Round(time.Millisecond), totalQueued, totalQueuedBytes, streamLen+1, streamQueuedBytes)
			}
			return nil
		}
		totalQueued := l.normalQueuedFrames
		totalQueuedBytes := l.normalQueuedBytes
		l.normalMu.Unlock()
		if !loggedWait && time.Since(started) >= 250*time.Millisecond && l.mux.t.Logger != nil {
			loggedWait = true
			l.mux.t.Logger.Printf("mux enqueue waiting role=%s stream=%016x kind=%d frame_seq=%d priority=false lane=%d normal_q=%d normal_q_bytes=%d stream_q=%d stream_q_bytes=%d", l.mux.role, frame.StreamID, frame.Kind, frame.Seq, l.idx, totalQueued, totalQueuedBytes, streamLen, streamBytes)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-muxFrameSendDone(frame):
			return context.Canceled
		case <-ticker.C:
		}
	}
}

func muxFrameSendDone(frame muxFrame) <-chan struct{} {
	if frame.sendContext != nil {
		return frame.sendContext.Done()
	}
	return nil
}

// Normal batches contain one stream. Urgent batches can share streams, so
// aborting one must not cancel the immutable bytes of another.
func muxNormalSendDone(frames []muxFrame) <-chan struct{} {
	if len(frames) != 0 && !muxPriorityBatch(frames) {
		return muxFrameSendDone(frames[0])
	}
	return nil
}

func muxNormalSendAborted(frames []muxFrame) bool {
	select {
	case <-muxNormalSendDone(frames):
		return true
	default:
		return false
	}
}

func muxNormalSendContext(ctx context.Context, frames []muxFrame) (context.Context, func()) {
	if len(frames) == 0 || muxPriorityBatch(frames) || frames[0].sendContext == nil {
		return ctx, func() {}
	}
	child, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(frames[0].sendContext, cancel)
	if frames[0].sendContext.Err() != nil {
		cancel()
	}
	return child, func() { stop(); cancel() }
}

func (m *driveMux) dropOutboundNormalFrames(key muxStreamKey) {
	if len(m.lanes) == 0 {
		return
	}
	l := m.lanes[m.frameLane(muxFrame{StreamID: key.StreamID})]
	l.normalMu.Lock()
	frames := l.normalQueues[key]
	l.normalQueuedFrames -= len(frames)
	l.normalQueuedBytes -= l.normalQueueBytes[key]
	delete(l.normalQueues, key)
	delete(l.normalQueueBytes, key)
	delete(l.normalQueueFirstAt, key)
	delete(l.normalQueuedStreams, key)
	for i, queued := range l.normalOrder {
		if queued == key {
			l.normalOrder = append(l.normalOrder[:i], l.normalOrder[i+1:]...)
			break
		}
	}
	l.normalMu.Unlock()
	completeMuxFrameAcks(frames, context.Canceled)
	l.signalNormalFrames()
}

func (l *muxLane) signalNormalFrames() {
	select {
	case l.normalWake <- struct{}{}:
	default:
	}
}

func (m *driveMux) normalizeFrameNamespace(frame muxFrame) muxFrame {
	if frame.ClientID == "" {
		frame.ClientID = strings.TrimSpace(m.t.ClientID)
	}
	if frame.RunID == "" {
		frame.RunID = strings.TrimSpace(m.t.RunID)
	}
	return frame
}

func (m *driveMux) frameLane(frame muxFrame) int {
	laneCount := uint64(len(m.lanes))
	if laneCount == 0 {
		return 0
	}
	home := int(frame.StreamID % laneCount)
	return home
}

func (l *muxLane) runBatchLoop(ctx context.Context) {
	go l.runUrgentBatchLoop(ctx)
	l.runFairNormalBatchLoop(ctx)
}

func (l *muxLane) runUrgentBatchLoop(ctx context.Context) {
	var pending []muxFrame
	for {
		var first muxFrame
		if len(pending) > 0 {
			first = pending[0]
			pending = pending[1:]
		} else {
			select {
			case <-ctx.Done():
				return
			case frame := <-l.urgent:
				first = frame
			}
			if first.Kind == 0 {
				continue
			}
		}
		frames := []muxFrame{first}
		streamIDs := []uint64{first.StreamID}
		bytes := muxBatchHeaderSize + encodedMuxFrameSize(first)
		timer := time.NewTimer(muxFlushDelay(first))
		flush := false
		batchLimit := l.mux.urgentBatchBytes()
		for !flush && len(frames) < muxMaxFrames && bytes < batchLimit {
			select {
			case frame := <-l.urgent:
				if !sameMuxUrgentBatchNamespace(first, frame) {
					pending = append(pending, frame)
					flush = true
					continue
				}
				if muxStreamIDIsNew(streamIDs, frame.StreamID) && len(streamIDs) >= muxUrgentCoalesceStreams {
					pending = append(pending, frame)
					flush = true
					continue
				}
				frameSize := encodedMuxFrameSize(frame)
				if bytes+frameSize > batchLimit {
					pending = append(pending, frame)
					flush = true
					continue
				}
				frames = append(frames, frame)
				if muxStreamIDIsNew(streamIDs, frame.StreamID) {
					streamIDs = append(streamIDs, frame.StreamID)
				}
				bytes += frameSize
			case <-timer.C:
				flush = true
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		select {
		case l.urgentUpload <- frames:
		case <-ctx.Done():
			return
		}
	}
}

func (m *driveMux) urgentBatchBytes() int {
	limit := muxUrgentCoalesceBatch
	if max := m.maxBatchBytes(); max > 0 && max < limit {
		limit = max
	}
	if limit < 1 {
		return muxUrgentCoalesceBatch
	}
	return limit
}

func sameMuxBatchNamespace(a, b muxFrame) bool {
	return a.ClientID == b.ClientID && a.RunID == b.RunID && a.StreamID == b.StreamID
}

func sameMuxUrgentBatchNamespace(a, b muxFrame) bool {
	return a.ClientID == b.ClientID && a.RunID == b.RunID && muxPriorityFrame(a) && muxPriorityFrame(b)
}

func muxStreamIDIsNew(streamIDs []uint64, streamID uint64) bool {
	for _, existing := range streamIDs {
		if existing == streamID {
			return false
		}
	}
	return true
}

func (l *muxLane) runFairNormalBatchLoop(ctx context.Context) {
	for {
		frames, ok := l.takeNormalBatch(ctx)
		if !ok {
			return
		}
		select {
		case l.upload <- frames:
		case <-ctx.Done():
			return
		}
	}
}

func (l *muxLane) takeNormalBatch(ctx context.Context) ([]muxFrame, bool) {
	for {
		l.normalMu.Lock()
		if l.normalQueuedFrames > 0 && len(l.normalOrder) > 0 {
			key := l.normalOrder[0]
			contended := len(l.normalOrder) > 1
			queue := l.normalQueues[key]
			if len(queue) == 0 {
				l.normalOrder = l.normalOrder[1:]
				l.normalQueuedStreams[key] = false
				delete(l.normalQueues, key)
				delete(l.normalQueueBytes, key)
				delete(l.normalQueueFirstAt, key)
				delete(l.normalQueuedStreams, key)
				l.normalMu.Unlock()
				continue
			}
			if l.shouldCorkNormalBatchLocked(key, queue, contended) {
				l.normalMu.Unlock()
				if !l.waitNormalSmallBatch(ctx) {
					return nil, false
				}
				continue
			}
			l.normalOrder = l.normalOrder[1:]
			l.normalQueuedStreams[key] = false
			first := queue[0]
			frames := []muxFrame{first}
			bytes := encodedMuxFrameSize(first)
			consumed := 1
			batchLimit := l.normalBatchLimit(contended)
			for consumed < len(queue) && len(frames) < muxMaxFrames && bytes < batchLimit {
				next := queue[consumed]
				if !sameMuxBatchNamespace(first, next) {
					break
				}
				nextBytes := encodedMuxFrameSize(next)
				if bytes+nextBytes > batchLimit && len(frames) > 0 {
					break
				}
				frames = append(frames, next)
				bytes += nextBytes
				consumed++
			}
			queue = queue[consumed:]
			l.normalQueuedFrames -= consumed
			l.normalQueuedBytes -= bytes
			if l.normalQueuedBytes < 0 {
				l.normalQueuedBytes = 0
			}
			if remainingBytes := l.normalQueueBytes[key] - bytes; remainingBytes > 0 {
				l.normalQueueBytes[key] = remainingBytes
			} else {
				delete(l.normalQueueBytes, key)
			}
			if len(queue) > 0 {
				l.normalQueues[key] = queue
				if !l.normalQueuedStreams[key] {
					l.normalOrder = append(l.normalOrder, key)
					l.normalQueuedStreams[key] = true
				}
			} else {
				delete(l.normalQueues, key)
				delete(l.normalQueueBytes, key)
				delete(l.normalQueueFirstAt, key)
				delete(l.normalQueuedStreams, key)
			}
			if l.mux.role == "exit" {
				l.rotateNormalPeerLocked(key)
			}
			remainingFrames := l.normalQueuedFrames
			remainingStreams := len(l.normalOrder)
			l.normalMu.Unlock()
			l.observeNormalSchedule(first, len(frames), bytes, batchLimit, contended, remainingStreams, remainingFrames)
			return frames, true
		}
		l.normalMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false
		case <-l.normalWake:
		}
	}
}

func (l *muxLane) shouldCorkNormalBatchLocked(key muxStreamKey, queue []muxFrame, contended bool) bool {
	if contended || len(queue) != 1 {
		return false
	}
	frame := queue[0]
	if frame.Kind != muxFrameData || muxPriorityFrame(frame) || encodedMuxFrameSize(frame) >= muxMinBatch {
		return false
	}
	firstAt := l.normalQueueFirstAt[key]
	if firstAt.IsZero() {
		return false
	}
	return time.Since(firstAt) < muxNormalSmallBatchDelay
}

func (l *muxLane) waitNormalSmallBatch(ctx context.Context) bool {
	timer := time.NewTimer(muxNormalSmallBatchDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (l *muxLane) normalBatchLimit(contended bool) int {
	limit := l.mux.normalBatchBytes()
	if contended && limit > muxNormalFairBatch {
		return muxNormalFairBatch
	}
	return limit
}

func (l *muxLane) observeNormalSchedule(first muxFrame, frames, bytes, batchLimit int, contended bool, remainingStreams, remainingFrames int) {
	if l.mux == nil || l.mux.t == nil || !l.mux.t.Observe || l.mux.t.Logger == nil {
		return
	}
	if !contended && remainingStreams == 0 {
		return
	}
	target, targetID := l.mux.streamObserveTarget(first.key())
	l.mux.t.Logger.Printf("mux send scheduler role=%s lane=%d stream=%016x target=%s target_id=%s frames=%d plain_bytes=%d batch_limit=%d queue_delay=%s contended=%t remaining_streams=%d remaining_frames=%d", l.mux.role, l.idx, first.StreamID, target, targetID, frames, bytes, batchLimit, muxFrameQueueDelay(first), contended, remainingStreams, remainingFrames)
}

func (l *muxLane) runUploadLoop(ctx context.Context, priorityOnly bool) {
	urgentBurst := 0
uploadLoop:
	for {
		preferNormal := !priorityOnly && urgentBurst >= muxUploadPriorityBurst
		frames, done := l.receiveUploadBatch(ctx, priorityOnly, preferNormal)
		if done {
			return
		}
		var batch muxPreparedUpload
		for attempt := 1; ; attempt++ {
			if muxNormalSendAborted(frames) {
				completeMuxFrameAcks(frames, context.Canceled)
				continue uploadLoop
			}
			var err error
			batch, err = l.prepareUploadBatchV4(ctx, frames)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			if muxNormalSendAborted(frames) {
				completeMuxFrameAcks(frames, context.Canceled)
				continue uploadLoop
			}
			if l.mux.reportTerminalTransportError(ctx, err) {
				l.failUploadBatch(ctx, frames, err, attempt)
				return
			}
			if attempt >= muxUploadMaxRetries {
				l.failUploadBatch(ctx, frames, err, attempt)
				continue uploadLoop
			}
			delay := muxRetryDelay(attempt)
			if l.mux.t.Logger != nil {
				bytes := muxBatchPlainBytes(frames)
				l.mux.t.Logger.Printf("mux upload prepare retry role=%s lane=%d priority=%t frames=%d plain_bytes=%d attempt=%d delay=%s error=%s", l.mux.role, l.idx, muxPriorityBatch(frames), len(frames), bytes, attempt, delay, errorSummary(err))
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-muxNormalSendDone(frames):
				timer.Stop()
				completeMuxFrameAcks(frames, context.Canceled)
				continue uploadLoop
			case <-timer.C:
			}
		}
		priorityBatch := batch.priority
		if priorityBatch {
			urgentBurst++
		} else {
			urgentBurst = 0
		}
		for attempt := 1; ; attempt++ {
			if muxNormalSendAborted(frames) {
				completeMuxFrameAcks(frames, context.Canceled)
				break
			}
			if err := l.uploadPreparedBatchV4(ctx, batch); err != nil {
				if ctx.Err() != nil {
					return
				}
				if muxNormalSendAborted(frames) {
					completeMuxFrameAcks(frames, context.Canceled)
					break
				}
				if l.mux.reportTerminalTransportError(ctx, err) {
					l.failUploadBatch(ctx, frames, err, attempt)
					return
				}
				if isDriveStorageQuotaExceeded(err) {
					if l.waitForStorageQuotaCleanupRetry(ctx, frames, attempt) {
						continue
					}
					if muxNormalSendAborted(frames) {
						completeMuxFrameAcks(frames, context.Canceled)
						break
					}
					l.failUploadBatch(ctx, frames, err, attempt)
					break
				}
				if attempt >= muxUploadMaxRetries {
					l.failUploadBatch(ctx, frames, err, attempt)
					break
				}
				delay := muxRetryDelay(attempt)
				if l.mux.t.Logger != nil {
					bytes := muxBatchPlainBytes(frames)
					l.mux.t.Logger.Printf("mux upload retry role=%s lane=%d priority=%t frames=%d plain_bytes=%d attempt=%d delay=%s error=%s", l.mux.role, l.idx, muxPriorityBatch(frames), len(frames), bytes, attempt, delay, errorSummary(err))
				}
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-muxNormalSendDone(frames):
					timer.Stop()
					completeMuxFrameAcks(frames, context.Canceled)
					continue uploadLoop
				case <-timer.C:
				}
				continue
			}
			break
		}
	}
}

func (l *muxLane) waitForStorageQuotaCleanupRetry(ctx context.Context, frames []muxFrame, attempt int) bool {
	if l == nil || l.mux == nil || attempt >= muxStorageQuotaMaxAttempts {
		return false
	}
	before := l.mux.cleanupDeleted.Load()
	l.mux.requestStoragePressureCleanup(ctx)
	delay := muxStorageQuotaRetryDelay(attempt)
	if l.mux.t != nil && l.mux.t.Logger != nil {
		bytes := muxBatchPlainBytes(frames)
		l.mux.t.Logger.Printf("mux upload storage quota cleanup retry role=%s lane=%d priority=%t frames=%d plain_bytes=%d attempt=%d delay=%s", l.mux.role, l.idx, muxPriorityBatch(frames), len(frames), bytes, attempt, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		if l.mux.cleanupDeleted.Load() > before {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-muxNormalSendDone(frames):
			return false
		case <-l.mux.cleanupProgress:
			if l.mux.cleanupDeleted.Load() > before {
				return true
			}
		case <-timer.C:
			return true
		}
	}
}

func muxStorageQuotaRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := muxStorageQuotaRetryBase << (attempt - 1)
	if delay > muxStorageQuotaRetryMax {
		delay = muxStorageQuotaRetryMax
	}
	return delay
}

type driveCleanupStore interface {
	Cleanup(ctx context.Context, opts DriveCleanupOptions) (DriveCleanupResult, error)
}

func (m *driveMux) requestStoragePressureCleanup(ctx context.Context) {
	if m == nil {
		return
	}
	m.requestCleanupKick()
	if m.t == nil || m.t.Data == nil {
		return
	}
	store, ok := m.t.Data.(driveCleanupStore)
	if !ok {
		return
	}
	now := time.Now()
	m.storageCleanupMu.Lock()
	if !m.storageCleanupLast.IsZero() && now.Sub(m.storageCleanupLast) < muxStorageCleanupCooldown {
		m.storageCleanupMu.Unlock()
		return
	}
	m.storageCleanupLast = now
	m.storageCleanupMu.Unlock()
	go m.runStoragePressureCleanup(ctx, store)
}

func (m *driveMux) runStoragePressureCleanup(ctx context.Context, store driveCleanupStore) {
	if m == nil || store == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, cleanupDeleteTimeout)
	defer cancel()
	currentPrefix := normalizeMuxTransport(m.transport) + "/"
	otherPrefix := "muxv4/"
	if currentPrefix == otherPrefix {
		otherPrefix = "muxv5/"
	}
	prefixes := []string{currentPrefix, otherPrefix, "bench-drive/"}
	if m.t != nil && m.t.MetadataSlotV1 {
		prefixes = append(prefixes, "slotv1/")
	}
	for _, prefix := range prefixes {
		olderThan := 10 * time.Minute
		if prefix == "muxv4/" || prefix == "muxv5/" || prefix == "slotv1/" {
			// An unprocessed mux object or active slot can outlive ten minutes.
			// Match the mailbox janitor's retention window rather than deleting
			// another client's live data under storage pressure.
			olderThan = 24 * time.Hour
		}
		result, err := store.Cleanup(cleanupCtx, DriveCleanupOptions{
			Prefix:            prefix,
			OlderThan:         olderThan,
			DeleteConcurrency: 2,
			MaxDeletes:        cleanupEmergencyDeleteBatch,
			DeleteDelay:       25 * time.Millisecond,
			MaxPages:          20000,
		})
		if err != nil {
			if m.t != nil && m.t.Logger != nil && cleanupCtx.Err() == nil {
				m.t.Logger.Printf("mux storage quota stale cleanup prefix=%s error=%s", prefix, errorSummary(err))
			}
			if cleanupCtx.Err() != nil {
				return
			}
			continue
		}
		if result.Deleted > 0 {
			m.markCleanupProgress(int64(result.Deleted))
		}
		if m.t != nil && m.t.Logger != nil && (result.Matched > 0 || result.Deleted > 0 || result.Failed > 0) {
			m.t.Logger.Printf("mux storage quota stale cleanup prefix=%s scanned=%d matched=%d deleted=%d failed=%d truncated=%t", prefix, result.Scanned, result.Matched, result.Deleted, result.Failed, result.Truncated)
		}
	}
}

func (m *driveMux) markCleanupProgress(count int64) {
	if m == nil || count <= 0 {
		return
	}
	m.cleanupDeleted.Add(count)
	if m.cleanupProgress == nil {
		return
	}
	select {
	case m.cleanupProgress <- struct{}{}:
	default:
	}
}

func (l *muxLane) failUploadBatch(ctx context.Context, frames []muxFrame, err error, attempts int) {
	if l == nil || l.mux == nil {
		return
	}
	if l.mux.t != nil && l.mux.t.Logger != nil {
		l.mux.t.Logger.Printf("mux upload terminal failure role=%s lane=%d priority=%t frames=%d plain_bytes=%d attempts=%d error=%s", l.mux.role, l.idx, muxPriorityBatch(frames), len(frames), muxBatchPlainBytes(frames), attempts, errorSummary(err))
	}
	completeMuxFrameAcks(frames, err)
	closed := map[muxStreamKey]struct{}{}
	for _, frame := range frames {
		key := frame.key()
		if key.StreamID == 0 {
			continue
		}
		if _, ok := closed[key]; ok {
			continue
		}
		closed[key] = struct{}{}
		l.mux.terminalCloseStreamKey(ctx, key, "mux_upload_failed", []byte("mux_upload_failed"), true)
	}
}

func isDriveStorageQuotaExceeded(err error) bool {
	var googleErr *GoogleAPIError
	return errors.As(err, &googleErr) && googleErr.IsStorageQuotaExceeded()
}

func isDriveNotFound(err error) bool {
	var googleErr *GoogleAPIError
	return errors.As(err, &googleErr) &&
		(googleErr.Status == http.StatusNotFound || normalizeGoogleErrorReason(googleErr.Reason) == "notfound")
}

func (l *muxLane) receiveUploadBatch(ctx context.Context, priorityOnly bool, preferNormal bool) ([]muxFrame, bool) {
	if preferNormal {
		select {
		case frames := <-l.upload:
			return frames, false
		default:
		}
	}
	select {
	case frames := <-l.urgentUpload:
		return frames, false
	default:
	}
	if priorityOnly {
		select {
		case <-ctx.Done():
			return nil, true
		case frames := <-l.urgentUpload:
			return frames, false
		}
	}
	select {
	case <-ctx.Done():
		return nil, true
	case frames := <-l.urgentUpload:
		return frames, false
	case frames := <-l.upload:
		return frames, false
	}
}

func muxFlushDelay(frame muxFrame) time.Duration {
	if muxPriorityFrame(frame) {
		return muxUrgentCoalesceDelay
	}
	return 25 * time.Millisecond
}

func muxPriorityFrame(frame muxFrame) bool {
	if frame.Priority {
		switch frame.Kind {
		case muxFrameOpen, muxFrameData, muxFrameFIN, muxFrameRST, muxFrameMetadataCapability:
			return true
		}
	}
	switch frame.Kind {
	case muxFrameOpen, muxFrameRST:
		return true
	default:
		return false
	}
}

func muxPriorityBatch(frames []muxFrame) bool {
	if len(frames) == 0 {
		return false
	}
	for _, frame := range frames {
		if !muxPriorityFrame(frame) {
			return false
		}
	}
	return true
}

func (l *muxLane) uploadBatch(ctx context.Context, frames []muxFrame) error {
	batch, err := l.prepareUploadBatchV4(ctx, frames)
	if err != nil {
		return err
	}
	return l.uploadPreparedBatchV4(ctx, batch)
}

func (l *muxLane) prepareUploadBatchV4(ctx context.Context, frames []muxFrame) (muxPreparedUpload, error) {
	ctx, releaseContext := muxNormalSendContext(ctx, frames)
	defer releaseContext()
	if len(frames) == 0 {
		return muxPreparedUpload{}, nil
	}
	clientID := frames[0].ClientID
	runID := frames[0].RunID
	if clientID == "" || runID == "" {
		return muxPreparedUpload{}, errors.New("mux upload batch missing client namespace")
	}
	priority := muxPriorityBatch(frames)
	frames, echoes := l.mux.injectMetadataCapabilities(frames)
	frames = l.mux.injectSlotOffer(frames)
	priority = muxPriorityBatch(frames)
	for _, frame := range frames[1:] {
		if frame.ClientID != clientID || frame.RunID != runID {
			return muxPreparedUpload{}, errors.New("mux upload batch mixed client namespace")
		}
		if !priority && frame.StreamID != frames[0].StreamID {
			return muxPreparedUpload{}, errors.New("mux normal upload batch mixed streams")
		}
	}
	raw, err := encodeMuxBatch(frames)
	if err != nil {
		return muxPreparedUpload{}, err
	}
	seq := l.seq.Add(1)
	aead, err := l.mux.laneAEAD(l.mux.transport, l.mux.sendDir, clientID, runID, l.idx, l.mux.epoch)
	if err != nil {
		return muxPreparedUpload{}, err
	}
	sealed, err := SealWithAEAD(aead, l.mux.t.SessionID, l.mux.sendDir, seq, raw, false)
	if err != nil {
		return muxPreparedUpload{}, err
	}
	streamIDs := muxBatchStreamIDs(frames)
	minSeq, maxSeq := muxBatchFrameSeqRange(frames)
	if len(streamIDs) != 1 {
		minSeq, maxSeq = 0, 0
	}
	name := muxObjectNameWithStreamIDsForTransport(l.mux.transport, l.mux.t.SessionID, l.mux.sendDir, clientID, runID, l.mux.epoch, frames[0].StreamID, streamIDs, l.idx, seq, len(frames), minSeq, maxSeq, len(raw), priority)
	metadataOnly := priority && len(sealed) <= l.mux.metadataBatchLimit(frames)
	if metadataOnly {
		name += driveMetadataOnlyNameSuffix
	}
	var driveID string
	if !priority {
		driveID, err = l.mux.reserveUploadObjectID(ctx)
		if err != nil {
			return muxPreparedUpload{}, err
		}
	}
	l.mux.markMetadataEchoes(echoes)
	return muxPreparedUpload{
		frames:       frames,
		priority:     priority,
		seq:          seq,
		name:         name,
		raw:          raw,
		sealed:       sealed,
		minSeq:       minSeq,
		maxSeq:       maxSeq,
		driveID:      driveID,
		metadataOnly: metadataOnly,
	}, nil
}

func (l *muxLane) uploadPreparedBatchV4(ctx context.Context, batch muxPreparedUpload) error {
	if len(batch.frames) == 0 {
		return nil
	}
	if l.mux.t.MetadataSlotAsyncV1 || l.mux.t.MetadataSlotPrimaryV1 {
		if l.handoffSlotDelivery(ctx, batch) {
			return nil // Ownership transferred; only publication or processing completes ACKs.
		}
	} else if l.mux.trySlotDelivery(ctx, batch) {
		completeMuxFrameAcks(batch.frames, nil)
		l.mux.t.markUpload()
		if l.mux.t.Observe && l.mux.t.Logger != nil {
			l.mux.t.Logger.Printf("mux slot delivery sender_ack role=%s lane=%d seq=%d stream=%016x record=%s sealed_bytes=%d", l.mux.role, l.idx, batch.seq, batch.frames[0].StreamID, targetFingerprint(batch.name), len(batch.sealed))
		}
		return nil
	}
	return l.uploadPreparedImmutableBatchV4(ctx, batch)
}

func (l *muxLane) uploadPreparedImmutableBatchV4(ctx context.Context, batch muxPreparedUpload) error {
	ctx, releaseContext := muxNormalSendContext(ctx, batch.frames)
	defer releaseContext()
	// Shadow mode remains a separate experiment with immutable delivery.
	l.mux.queueSlotShadow(batch)
	if store, ok := l.mux.t.Data.(driveQuotaWaitStore); ok {
		if err := store.WaitForDriveQuota(ctx, "mux_upload"); err != nil {
			return err
		}
	}
	pickedAt := time.Now()
	release, err := l.mux.t.acquireUploadSlotBytes(ctx, batch.priority)
	if err != nil {
		return err
	}
	slotWait := time.Since(pickedAt)
	started := time.Now()
	opCtx, cancel := context.WithTimeout(ctx, muxDriveAttemptTimeout(len(batch.sealed), batch.priority, l.mux.t.RouteProxy != ""))
	if batch.metadataOnly {
		store, ok := l.mux.t.Data.(MetadataOnlyPriorityStore)
		if !ok || !store.MetadataOnlyPriorityEnabled() {
			err = errors.New("metadata-only priority store became unavailable")
		} else {
			_, err = store.PutMetadataOnlyObject(opCtx, batch.name, batch.sealed)
		}
	} else if store, ok := l.mux.t.Data.(ObjectPutIDStore); ok && batch.driveID != "" {
		_, err = store.PutObjectWithID(opCtx, batch.driveID, batch.name, batch.sealed)
	} else if store, ok := l.mux.t.Data.(ObjectPutStore); ok {
		_, err = store.PutObject(opCtx, batch.name, batch.sealed)
	} else {
		err = l.mux.t.Data.Put(opCtx, batch.name, batch.sealed)
	}
	cancel()
	release(err, int64(len(batch.sealed)))
	duration := time.Since(started)
	if l.mux.t.Logger != nil && (l.mux.t.Observe || err != nil || duration >= l.mux.t.slowDriveThreshold()) {
		target, targetID := l.mux.streamObserveTarget(batch.frames[0].key())
		loggedAt := time.Now()
		l.mux.t.Logger.Printf("mux upload role=%s lane=%d seq=%d priority=%t stream=%016x target=%s target_id=%s frames=%d frame_seq_min=%d frame_seq_max=%d plain_bytes=%d sealed_bytes=%d queue_delay=%s slot_wait=%s put_duration=%s duration=%s total_delay=%s urgent_q=%d normal_q=%d urgent_upload_q=%d normal_upload_q=%d idempotent=%t error=%s", l.mux.role, l.idx, batch.seq, batch.priority, batch.frames[0].StreamID, target, targetID, len(batch.frames), batch.minSeq, batch.maxSeq, len(batch.raw), len(batch.sealed), muxFrameQueueDelayAt(batch.frames[0], pickedAt), slotWait.Round(time.Millisecond), duration.Round(time.Millisecond), duration.Round(time.Millisecond), muxFrameTotalDelayAt(batch.frames[0], loggedAt, pickedAt), len(l.urgent), l.normalQueueLen(), len(l.urgentUpload), len(l.upload), batch.driveID != "", errorSummary(err))
	}
	if errorSummary(err) == "storage_quota_exceeded" {
		l.mux.requestCleanupKick()
	}
	if err == nil {
		completeMuxFrameAcks(batch.frames, nil)
		l.mux.t.markUpload()
		l.mux.wakeReceiver()
	}
	return err
}

func (l *muxLane) normalQueueLen() int {
	l.normalMu.Lock()
	defer l.normalMu.Unlock()
	return l.normalQueuedFrames
}

func (m *driveMux) reserveUploadObjectID(ctx context.Context) (string, error) {
	if m == nil || m.t == nil || m.t.Data == nil {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, ok := m.t.Data.(ObjectPutIDStore); !ok {
		return "", nil
	}
	reserver, ok := m.t.Data.(ObjectIDReserveStore)
	if !ok {
		return "", nil
	}
	m.uploadIDMu.Lock()
	defer m.uploadIDMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !m.uploadIDReserveDisabledTill.IsZero() && time.Now().Before(m.uploadIDReserveDisabledTill) {
		return "", nil
	}
	if len(m.uploadIDPool) == 0 {
		opCtx, cancel := context.WithTimeout(ctx, muxDriveAttemptTimeout(0, true, m.t.RouteProxy != ""))
		ids, err := reserver.GenerateObjectIDs(opCtx, muxUploadIDPoolSize)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if m.t.Logger != nil && ctx.Err() == nil {
				m.t.Logger.Printf("mux upload id reserve disabled role=%s count=%d backoff=%s error=%s", m.role, muxUploadIDPoolSize, time.Minute, errorSummary(err))
			}
			m.uploadIDReserveDisabledTill = time.Now().Add(time.Minute)
			return "", nil
		}
		m.uploadIDPool = append(m.uploadIDPool, ids...)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(m.uploadIDPool) == 0 {
		m.uploadIDReserveDisabledTill = time.Now().Add(time.Minute)
		return "", nil
	}
	id := m.uploadIDPool[0]
	copy(m.uploadIDPool, m.uploadIDPool[1:])
	m.uploadIDPool = m.uploadIDPool[:len(m.uploadIDPool)-1]
	id = strings.TrimSpace(id)
	if id == "" {
		m.uploadIDReserveDisabledTill = time.Now().Add(time.Minute)
		return "", nil
	}
	return id, nil
}

func (m *driveMux) runReceiveLoop(ctx context.Context) {
	ticker := time.NewTicker(m.t.PollInterval)
	defer ticker.Stop()
	tickerDelay := m.t.PollInterval
	for {
		// The client only receives replies to its own streams. With no open
		// stream, wait for a local upload or one final cleanup list.
		if m.role == "client" && m.active.Load() == 0 {
			if drainAt := m.clientFinalDrainAt.Load(); drainAt > 0 {
				if delay := time.Until(time.Unix(0, drainAt)); delay > 0 {
					timer := time.NewTimer(delay)
					select {
					case <-ctx.Done():
						timer.Stop()
						return
					case <-m.recvWake:
						timer.Stop()
					case <-timer.C:
					}
				}
				if m.active.Load() == 0 && time.Now().UnixNano() >= drainAt && m.clientFinalDrainAt.CompareAndSwap(drainAt, 0) {
					m.pollMuxObjectsWithNormal(ctx, true)
				}
			} else {
				select {
				case <-ctx.Done():
					return
				case <-m.recvWake:
				}
			}
			if m.active.Load() == 0 {
				continue
			}
			resetTicker(ticker, m.t.PollInterval)
			tickerDelay = m.t.PollInterval
		}
		m.pollMuxObjects(ctx)
		if delay := m.pollDelay(); delay != tickerDelay {
			resetTicker(ticker, delay)
			tickerDelay = delay
		}
		if !waitForMuxPoll(ctx, ticker.C, m.recvWake) {
			return
		}
	}
}

// A tick and a wake already pending before the next list can share that list.
// Signals arriving during the list stay queued for the following pass.
func waitForMuxPoll(ctx context.Context, ticks <-chan time.Time, wakes <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case <-ticks:
		select {
		case <-wakes:
		default:
		}
	case <-wakes:
		select {
		case <-ticks:
		default:
		}
	}
	return ctx.Err() == nil
}

func resetTicker(ticker *time.Ticker, delay time.Duration) {
	if delay <= 0 {
		return
	}
	ticker.Stop()
	select {
	case <-ticker.C:
	default:
	}
	ticker.Reset(delay)
}

func (m *driveMux) wakeReceiver() {
	select {
	case m.recvWake <- struct{}{}:
	default:
	}
}

func (m *driveMux) pollDelay() time.Duration {
	if m.t.burstPollActive(time.Now()) {
		return m.t.BurstPollInterval
	}
	if m.role == "exit" && m.active.Load() == 0 && !m.t.recentActivity() {
		if m.t.PollInterval < idleOpenPollInterval {
			return idleOpenPollInterval
		}
	}
	return m.t.PollInterval
}

func (m *driveMux) pollMuxObjects(ctx context.Context) bool {
	return m.pollMuxObjectsWithNormal(ctx, false)
}

func (m *driveMux) pollMuxObjectsWithNormal(ctx context.Context, forceNormal bool) bool {
	prefix := m.recvPrefix()
	if _, ok := m.t.Data.(FreshListContainsPageStatusStore); ok && m.t.AdaptiveMuxDiscovery {
		pollSequence := m.adaptivePollSequence.Add(1)
		var firstInfos []ObjectInfo
		var firstErr error
		combinedWork := m.pollMuxObjectsFromPrefix(ctx, prefix, "prefix_adaptive_first", func(ctx context.Context, prefix string) ([]ObjectInfo, error) {
			firstInfos, firstErr = m.listRecvMuxObjectsAdaptive(ctx, prefix, 1)
			return firstInfos, firstErr
		}, parseMuxObjectInfo, m.hasListFreshPageToken, m.rewindListSinceForMetas)
		priorityWork := false
		if m.hasPriorityRetryPending() || m.hasListFreshPartial() || m.hasPriorityListPartial() {
			priorityListOK := false
			priorityWork = m.pollMuxObjectsFromPrefix(ctx, prefix, "prefix_priority_fallback", func(ctx context.Context, prefix string) ([]ObjectInfo, error) {
				infos, err := m.listRecvMuxObjectsByClass(ctx, prefix, "/p0/", &m.priorityListMu, &m.priorityListSince, &m.priorityListPageToken, false)
				priorityListOK = err == nil
				return infos, err
			}, parseMuxObjectInfo, func() bool {
				return m.hasListFreshPageTokenFor(&m.priorityListMu, &m.priorityListPageToken)
			}, func(metas []muxObjectMeta) {
				m.rewindListSinceForMetasLocked(metas, &m.priorityListMu, &m.priorityListSince, &m.priorityListPageToken)
			})
			if priorityListOK && !m.hasPriorityListPartial() {
				m.reconcilePriorityRetries(ctx, prefix, pollSequence)
			}
		}
		if firstErr == nil && m.hasListFreshPageToken() {
			continuationWork := m.pollMuxObjectsFromPrefix(ctx, prefix, "prefix_adaptive_continuation", func(ctx context.Context, prefix string) ([]ObjectInfo, error) {
				infos, err := m.listRecvMuxObjectsAdaptive(ctx, prefix, muxAdaptiveCombinedListPages-1)
				if err == nil && !m.hasListFreshPartial() {
					// The last page can be empty. Include the first page when
					// advancing only after the full scan completes; a later
					// enqueue rewind can still move this cursor back.
					m.advanceListSince(firstInfos)
				}
				return infos, err
			}, parseMuxObjectInfo, m.hasListFreshPageToken, m.rewindListSinceForMetas)
			combinedWork = combinedWork || continuationWork
		}
		receiveGapWork := m.maintainReceiveGaps(ctx)
		pendingOpenWork := m.maintainPendingOpens(ctx)
		return combinedWork || priorityWork || receiveGapWork || pendingOpenWork
	}
	if _, ok := m.t.Data.(FreshListContainsPageStatusStore); ok && !m.t.CombinedMuxDiscovery {
		priorityWork := m.pollMuxObjectsFromPrefix(ctx, prefix, "prefix_priority", func(ctx context.Context, prefix string) ([]ObjectInfo, error) {
			return m.listRecvMuxObjectsByClass(ctx, prefix, "/p0/", &m.priorityListMu, &m.priorityListSince, &m.priorityListPageToken, false)
		}, parseMuxObjectInfo, func() bool {
			return m.hasListFreshPageTokenFor(&m.priorityListMu, &m.priorityListPageToken)
		}, func(metas []muxObjectMeta) {
			m.rewindListSinceForMetasLocked(metas, &m.priorityListMu, &m.priorityListSince, &m.priorityListPageToken)
		})
		receiveGapWork := m.maintainReceiveGaps(ctx)
		pendingOpenWork := m.maintainPendingOpens(ctx)
		gapWork := receiveGapWork || pendingOpenWork
		now := time.Now()
		if !forceNormal && !m.shouldPollNormalMuxObjects(now) {
			return priorityWork || gapWork
		}
		m.normalListLastPoll = now
		normalWork := m.pollMuxObjectsFromPrefix(ctx, prefix, "prefix_normal", func(ctx context.Context, prefix string) ([]ObjectInfo, error) {
			return m.listRecvMuxObjectsByClass(ctx, prefix, "/p1/", &m.listMu, &m.listSince, &m.listPageToken, true)
		}, parseMuxObjectInfo, func() bool { return false }, m.rewindListSinceForMetas)
		return priorityWork || normalWork || gapWork
	}
	work := m.pollMuxObjectsFromPrefix(ctx, prefix, m.discoverySource(), m.listRecvMuxObjects, parseMuxObjectInfo, m.hasListFreshPageToken, m.rewindListSinceForMetas)
	receiveGapWork := m.maintainReceiveGaps(ctx)
	pendingOpenWork := m.maintainPendingOpens(ctx)
	return work || receiveGapWork || pendingOpenWork
}

func (m *driveMux) pollMuxObjectsFromPrefix(ctx context.Context, prefix, source string, listFn func(context.Context, string) ([]ObjectInfo, error), parseFn func(ObjectInfo) (muxObjectMeta, bool), hasMoreFn func() bool, rewindFn func([]muxObjectMeta)) bool {
	started := time.Now()
	infos, err := listFn(ctx, prefix)
	listDuration := time.Since(started)
	m.t.markSlowList(listDuration)
	if err != nil {
		m.reportTerminalTransportError(ctx, err)
		if m.t.Logger != nil && ctx.Err() == nil {
			m.t.Logger.Printf("mux list direction=%s failed: %v", directionName(m.recvDir), err)
		}
		return false
	}
	metas := make([]muxObjectMeta, 0, len(infos))
	for _, info := range infos {
		meta, ok := parseFn(info)
		if !ok || meta.Name == "" {
			continue
		}
		if !controlIsFresh(info, m.startedAt) {
			m.markSeen(meta.Name)
			continue
		}
		if m.isKnownMuxObject(meta) {
			continue
		}
		metas = append(metas, meta)
	}
	metas = orderMuxMetas(metas)
	if m.t.Observe && m.t.Logger != nil {
		m.t.Logger.Printf("mux poll role=%s direction=%s source=%s prefix=%s infos=%d metas=%d seen=%d duration=%s", m.role, directionName(m.recvDir), source, muxShortName(prefix), len(infos), len(metas), len(infos)-len(metas), listDuration.Round(time.Millisecond))
	}
	if len(metas) == 0 {
		return hasMoreFn()
	}
	enqueued := 0
	var failed []muxObjectMeta
	for _, meta := range metas {
		if m.enqueueMuxObject(ctx, meta) {
			enqueued++
			continue
		}
		if !m.isKnown(meta.Name) {
			failed = append(failed, meta)
		}
	}
	if len(failed) > 0 && rewindFn != nil {
		rewindFn(failed)
	}
	return enqueued > 0 || hasMoreFn()
}

func (m *driveMux) recvPrefix() string {
	if m.role == "exit" {
		return muxDirPrefixForTransport(m.transport, m.t.SessionID, m.recvDir, "", "")
	}
	return muxDirPrefixForTransport(m.transport, m.t.SessionID, m.recvDir, m.t.ClientID, m.t.RunID)
}

func (m *driveMux) shouldPollNormalMuxObjects(now time.Time) bool {
	if m == nil {
		return false
	}
	// A bounded list can leave older p1 objects behind even after the last
	// stream becomes idle. Finish that scan instead of stranding the page.
	if m.normalListRetryHead || m.hasListFreshPageTokenFor(&m.listMu, &m.listPageToken) {
		return m.normalListLastPoll.IsZero() || now.Sub(m.normalListLastPoll) >= m.normalActivePollInterval()
	}
	m.recvNormalMu.Lock()
	hasGaps := len(m.recvGaps) > 0
	hasNormalWork := len(m.recvNormalFlows) > 0 || len(m.recvNormalActive) > 0
	m.recvNormalMu.Unlock()
	if hasGaps {
		return true
	}
	if hasNormalWork {
		return m.normalListLastPoll.IsZero() || now.Sub(m.normalListLastPoll) >= m.normalActivePollInterval()
	}
	if m.active.Load() <= 0 {
		return false
	}
	return m.normalListLastPoll.IsZero() || now.Sub(m.normalListLastPoll) >= m.normalActivePollInterval()
}

func (m *driveMux) normalActivePollInterval() time.Duration {
	if m == nil || m.t == nil || m.t.PollInterval <= 0 {
		return muxNormalActivePollInterval
	}
	interval := 4 * m.t.PollInterval
	if interval < muxNormalActivePollMin {
		return muxNormalActivePollMin
	}
	if interval > muxNormalActivePollInterval {
		return muxNormalActivePollInterval
	}
	return interval
}

func (m *driveMux) listRecvMuxObjects(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if store, ok := m.t.Data.(FreshListPageStatusStore); ok {
		return m.listRecvMuxObjectsFresh(ctx, prefix, func(ctx context.Context, since time.Time, pageToken string) (ObjectListInfo, error) {
			return store.ListFreshPageStatus(ctx, prefix, since, pageToken)
		})
	}
	if store, ok := m.t.Data.(FreshListStatusStore); ok {
		result, err := store.ListFreshStatus(ctx, prefix, m.listFreshSince())
		if err == nil && !result.Truncated {
			m.advanceListSince(result.Objects)
		}
		if err == nil && (result.Truncated || result.Incomplete) && m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux list fresh partial role=%s direction=%s prefix=%s infos=%d since=%s truncated=%t incomplete=%t", m.role, directionName(m.recvDir), muxShortName(prefix), len(result.Objects), m.listFreshSince().Format(time.RFC3339Nano), result.Truncated, result.Incomplete)
		}
		return result.Objects, err
	}
	if store, ok := m.t.Data.(FreshListStore); ok {
		infos, err := store.ListFresh(ctx, prefix, m.listFreshSince())
		if err == nil {
			m.advanceListSince(infos)
		}
		return infos, err
	}
	return m.listMuxObjectsByPrefix(ctx, prefix)
}

func (m *driveMux) listRecvMuxObjectsAdaptive(ctx context.Context, prefix string, maxPages int) ([]ObjectInfo, error) {
	return m.listRecvMuxObjectsFresh(ctx, prefix, func(ctx context.Context, since time.Time, pageToken string) (ObjectListInfo, error) {
		var result ObjectListInfo
		var err error
		if store, ok := m.t.Data.(AdaptiveMuxListPageStatusStore); ok {
			result, err = store.ListFreshAdaptiveMuxPageStatus(ctx, prefix, since, pageToken, maxPages)
		} else {
			// Other stores can still opt in through the existing bounded
			// prefix query. DriveStore uses its configured normal page size.
			store := m.t.Data.(FreshListContainsPageStatusStore)
			result, err = store.ListFreshContainsPageStatus(ctx, []string{prefix}, since, pageToken, maxPages)
		}
		if err != nil {
			return result, err
		}
		// Drive's "name contains" is broader than a prefix. Match the legacy
		// ListFreshPageStatus filter before advancing the shared cursor.
		filtered := result.Objects[:0]
		for _, object := range result.Objects {
			if strings.HasPrefix(object.Name, prefix) {
				filtered = append(filtered, object)
			}
		}
		result.Objects = filtered
		return result, nil
	})
}

func (m *driveMux) listRecvMuxObjectsFresh(ctx context.Context, prefix string, listFn func(context.Context, time.Time, string) (ObjectListInfo, error)) ([]ObjectInfo, error) {
	since, pageToken := m.listFreshCursor()
	result, err := listFn(ctx, since, pageToken)
	if err != nil && pageToken != "" && isDrivePageTokenRejected(err) {
		m.setListFreshPageToken("")
		if m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux list page token rejected role=%s direction=%s prefix=%s error=%s", m.role, directionName(m.recvDir), muxShortName(prefix), errorSummary(err))
		}
		result, err = listFn(ctx, since, "")
	}
	if err == nil {
		m.setListFreshPartial(result.Truncated || result.Incomplete)
	}
	if err == nil && result.Truncated && !result.Incomplete && result.NextPageToken != "" {
		m.setListFreshPageToken(result.NextPageToken)
		if m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux list fresh truncated role=%s direction=%s prefix=%s infos=%d since=%s next_page=%t", m.role, directionName(m.recvDir), muxShortName(prefix), len(result.Objects), since.Format(time.RFC3339Nano), result.NextPageToken != "")
		}
	} else if err == nil && (result.Truncated || result.Incomplete) {
		m.setListFreshPageToken("")
		if m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux list fresh partial role=%s direction=%s prefix=%s infos=%d since=%s truncated=%t incomplete=%t", m.role, directionName(m.recvDir), muxShortName(prefix), len(result.Objects), since.Format(time.RFC3339Nano), result.Truncated, result.Incomplete)
		}
	} else if err == nil {
		m.setListFreshPageToken("")
		m.advanceListSince(result.Objects)
	}
	return result.Objects, err
}

func (m *driveMux) listRecvMuxObjectsByClass(ctx context.Context, prefix, classNeedle string, mu *sync.Mutex, since *time.Time, pageToken *string, sliding bool) ([]ObjectInfo, error) {
	store, ok := m.t.Data.(FreshListContainsPageStatusStore)
	if !ok {
		return m.listRecvMuxObjects(ctx, prefix)
	}
	if mu == nil || since == nil || pageToken == nil {
		return nil, errors.New("mux class list cursor is nil")
	}
	cursor, cursorPageToken := m.listFreshCursorFor(mu, since, pageToken)
	if mu == &m.priorityListMu || (sliding && mu == &m.listMu) {
		return m.listRecvSlidingClass(ctx, store, prefix, classNeedle, cursor, cursorPageToken, mu == &m.priorityListMu)
	}
	requestPageToken := cursorPageToken
	if sliding {
		requestPageToken = ""
	}
	result, err := store.ListFreshContainsPageStatus(ctx, []string{prefix, classNeedle}, cursor, requestPageToken, muxFreshClassListPages)
	if err != nil && requestPageToken != "" && isDrivePageTokenRejected(err) {
		m.clearListPageTokenFor(mu, pageToken)
		if m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux list page token rejected role=%s direction=%s class=%s prefix=%s error=%s", m.role, directionName(m.recvDir), strings.Trim(classNeedle, "/"), muxShortName(prefix), errorSummary(err))
		}
		result, err = store.ListFreshContainsPageStatus(ctx, []string{prefix, classNeedle}, cursor, "", muxFreshClassListPages)
	}
	switch {
	case err != nil:
	case !sliding && result.Truncated && !result.Incomplete && result.NextPageToken != "":
		m.setListPageTokenFor(mu, pageToken, result.NextPageToken)
	case !sliding && (result.Truncated || result.Incomplete):
		m.clearListPageTokenFor(mu, pageToken)
	case sliding && !result.Truncated && !result.Incomplete:
		m.advanceListSinceFor(result.Objects, mu, since, pageToken)
	case sliding:
		m.clearListPageTokenFor(mu, pageToken)
	default:
		m.advanceListSinceFor(result.Objects, mu, since, pageToken)
	}
	if err == nil && (result.Truncated || result.Incomplete) && m.t != nil && m.t.Logger != nil {
		m.t.Logger.Printf("mux list fresh sliding role=%s direction=%s class=%s prefix=%s infos=%d since=%s truncated=%t incomplete=%t", m.role, directionName(m.recvDir), strings.Trim(classNeedle, "/"), muxShortName(prefix), len(result.Objects), cursor.Format(time.RFC3339Nano), result.Truncated, result.Incomplete)
	}
	return result.Objects, err
}

// A class scan is at most four Drive pages per poll. During a continuation,
// one page checks the head for new traffic and three advance the older scan.
func (m *driveMux) listRecvSlidingClass(ctx context.Context, store FreshListContainsPageStatusStore, prefix, classNeedle string, since time.Time, pageToken string, priority bool) ([]ObjectInfo, error) {
	mu, listSince, listToken, scanSince := &m.listMu, &m.listSince, &m.listPageToken, &m.normalListScanSince
	if priority {
		mu, listSince, listToken, scanSince = &m.priorityListMu, &m.priorityListSince, &m.priorityListPageToken, &m.priorityListScanSince
	}
	markPartial := func(partial bool) {
		if priority {
			mu.Lock()
			m.priorityListPartial = partial
			mu.Unlock()
		}
	}
	contains := []string{prefix, classNeedle}
	if pageToken == "" {
		result, err := store.ListFreshContainsPageStatus(ctx, contains, since, "", muxFreshClassListPages)
		if err != nil {
			return nil, err
		}
		if !priority && !result.Incomplete {
			m.normalListRetryHead = false
		}
		markPartial(result.Truncated || result.Incomplete)
		if result.Truncated && !result.Incomplete && result.NextPageToken != "" {
			mu.Lock()
			*scanSince = m.nextListSince(result.Objects)
			*listToken = result.NextPageToken
			mu.Unlock()
		} else if result.Truncated || result.Incomplete {
			m.clearListPageTokenFor(mu, listToken)
		} else {
			m.advanceListSinceFor(result.Objects, mu, listSince, listToken)
		}
		m.logSlidingNormalList(prefix, classNeedle, since, result)
		return result.Objects, nil
	}

	// Continue first so a rejected Drive token can fall back to the full
	// four-page head scan without spending a fifth successful page.
	result, err := store.ListFreshContainsPageStatus(ctx, contains, since, pageToken, muxFreshClassListPages-1)
	if err != nil && isDrivePageTokenRejected(err) {
		m.clearListPageTokenFor(mu, listToken)
		if m.t != nil && m.t.Logger != nil {
			m.t.Logger.Printf("mux list page token rejected role=%s direction=%s class=%s prefix=%s error=%s", m.role, directionName(m.recvDir), strings.Trim(classNeedle, "/"), muxShortName(prefix), errorSummary(err))
		}
		return m.listRecvSlidingClass(ctx, store, prefix, classNeedle, since, "", priority)
	}
	if err != nil {
		return nil, err
	}
	// Replay head arrivals from the saved watermark next cycle so a burst
	// larger than the head page cannot be skipped at completion.
	head, headErr := store.ListFreshContainsPageStatus(ctx, contains, since, "", 1)
	if headErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if priority {
			// Keep the admitted older work and retry from a fresh head next
			// time without advancing the watermark past new opens.
			m.reportTerminalTransportError(ctx, headErr)
			m.clearListPageTokenFor(mu, listToken)
			markPartial(true)
			return result.Objects, nil
		}
		if m.reportTerminalTransportError(ctx, headErr) {
			return nil, headErr
		}
		if m.t.Logger != nil {
			m.t.Logger.Printf("mux normal list head refresh failed role=%s pages_kept=%d error=%s", m.role, result.Pages, errorSummary(headErr))
		}
		// The continuation was independently verified. Its original head
		// watermark covers arrivals during the failed refresh on the next scan.
		head = ObjectListInfo{}
	}
	result.Objects = append(result.Objects, head.Objects...)
	result.Pages += head.Pages
	markPartial(result.Truncated || result.Incomplete || head.Incomplete)
	if !priority {
		m.normalListRetryHead = headErr != nil || (m.normalListRetryHead && head.Incomplete)
	}
	mu.Lock()
	// A worker may have rewound the scan while either request was in flight.
	if *listToken == pageToken {
		if result.Truncated && !result.Incomplete && result.NextPageToken != "" && !head.Incomplete {
			*listToken = result.NextPageToken
		} else {
			if !result.Truncated && !result.Incomplete && !head.Incomplete && scanSince.After(*listSince) {
				*listSince = *scanSince
			}
			*listToken = ""
			*scanSince = time.Time{}
		}
	}
	mu.Unlock()
	m.logSlidingNormalList(prefix, classNeedle, since, result)
	return result.Objects, nil
}

func (m *driveMux) logSlidingNormalList(prefix, classNeedle string, since time.Time, result ObjectListInfo) {
	if (result.Truncated || result.Incomplete) && m.t != nil && m.t.Logger != nil {
		m.t.Logger.Printf("mux list fresh sliding role=%s direction=%s class=%s prefix=%s infos=%d since=%s truncated=%t incomplete=%t", m.role, directionName(m.recvDir), strings.Trim(classNeedle, "/"), muxShortName(prefix), len(result.Objects), since.Format(time.RFC3339Nano), result.Truncated, result.Incomplete)
	}
}

func (m *driveMux) listFreshSince() time.Time {
	if m == nil {
		return time.Time{}
	}
	m.listMu.Lock()
	defer m.listMu.Unlock()
	if m.listSince.IsZero() {
		return m.startedAt
	}
	return m.listSince
}

func (m *driveMux) listFreshSinceFor(mu *sync.Mutex, since *time.Time) time.Time {
	if m == nil || mu == nil || since == nil {
		return time.Time{}
	}
	mu.Lock()
	defer mu.Unlock()
	if since.IsZero() {
		return m.startedAt
	}
	return *since
}

func (m *driveMux) listFreshCursor() (time.Time, string) {
	if m == nil {
		return time.Time{}, ""
	}
	m.listMu.Lock()
	defer m.listMu.Unlock()
	since := m.listSince
	if since.IsZero() {
		since = m.startedAt
	}
	return since, m.listPageToken
}

func (m *driveMux) listFreshCursorFor(mu *sync.Mutex, since *time.Time, pageToken *string) (time.Time, string) {
	if m == nil || mu == nil || since == nil || pageToken == nil {
		return time.Time{}, ""
	}
	mu.Lock()
	defer mu.Unlock()
	cursor := *since
	if cursor.IsZero() {
		cursor = m.startedAt
	}
	return cursor, strings.TrimSpace(*pageToken)
}

func (m *driveMux) setListFreshPageToken(pageToken string) {
	if m == nil {
		return
	}
	m.listMu.Lock()
	m.listPageToken = strings.TrimSpace(pageToken)
	m.listMu.Unlock()
}

func (m *driveMux) setListPageTokenFor(mu *sync.Mutex, pageToken *string, value string) {
	if m == nil || mu == nil || pageToken == nil {
		return
	}
	mu.Lock()
	*pageToken = strings.TrimSpace(value)
	mu.Unlock()
}

func (m *driveMux) hasListFreshPageToken() bool {
	if m == nil {
		return false
	}
	m.listMu.Lock()
	defer m.listMu.Unlock()
	return strings.TrimSpace(m.listPageToken) != ""
}

func (m *driveMux) setListFreshPartial(partial bool) {
	if m == nil {
		return
	}
	m.listMu.Lock()
	m.listPartial = partial
	m.listMu.Unlock()
}

func (m *driveMux) hasListFreshPartial() bool {
	if m == nil {
		return false
	}
	m.listMu.Lock()
	defer m.listMu.Unlock()
	return m.listPartial
}

func (m *driveMux) hasPriorityListPartial() bool {
	if m == nil {
		return false
	}
	m.priorityListMu.Lock()
	defer m.priorityListMu.Unlock()
	return m.priorityListPartial
}

// A complete p0 list is not enough to retire a retry: the object may have
// been omitted by an eventually consistent search while still not queued.
func (m *driveMux) hasPriorityRetryPending() bool {
	if m == nil {
		return false
	}
	m.priorityListMu.Lock()
	keys := make([]muxPriorityRetryKey, 0, len(m.priorityRetryObjects))
	for key := range m.priorityRetryObjects {
		keys = append(keys, key)
	}
	m.priorityListMu.Unlock()
	for _, key := range keys {
		if m.priorityRetryAccepted(key) {
			m.priorityListMu.Lock()
			delete(m.priorityRetryObjects, key)
			m.priorityListMu.Unlock()
		}
	}
	m.priorityListMu.Lock()
	pending := len(m.priorityRetryObjects) != 0
	m.priorityListMu.Unlock()
	return pending
}

func (m *driveMux) priorityRetryAccepted(key muxPriorityRetryKey) bool {
	if key.id == "" {
		return m.isKnown(key.name)
	}
	m.seenMu.Lock()
	_, accepted := m.knownIDs[key.name][key.id]
	m.seenMu.Unlock()
	return accepted
}

func (m *driveMux) reconcilePriorityRetries(ctx context.Context, prefix string, pollSequence uint64) {
	store, ok := m.t.Data.(MuxObjectMetadataStore)
	if !ok || ctx.Err() != nil {
		return
	}
	now := time.Now()
	m.priorityListMu.Lock()
	type candidate struct {
		key   muxPriorityRetryKey
		state muxPriorityRetryState
	}
	eligible := make([]candidate, 0, len(m.priorityRetryObjects))
	for key, state := range m.priorityRetryObjects {
		if key.id == "" || state.addedPoll >= pollSequence || (!state.lastProbe.IsZero() && now.Sub(state.lastProbe) < muxPriorityRetryProbeInterval) {
			continue
		}
		eligible = append(eligible, candidate{key: key, state: state})
	}
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if !a.state.lastProbe.Equal(b.state.lastProbe) {
			return a.state.lastProbe.Before(b.state.lastProbe)
		}
		if !a.state.addedAt.Equal(b.state.addedAt) {
			return a.state.addedAt.Before(b.state.addedAt)
		}
		if a.key.name != b.key.name {
			return a.key.name < b.key.name
		}
		return a.key.id < b.key.id
	})
	keys := make([]muxPriorityRetryKey, 0, muxPriorityRetryProbeLimit)
	for _, item := range eligible {
		key, state := item.key, item.state
		state.lastProbe = now
		m.priorityRetryObjects[key] = state
		keys = append(keys, key)
		if len(keys) == muxPriorityRetryProbeLimit {
			break
		}
	}
	m.priorityListMu.Unlock()
	for _, key := range keys {
		if m.priorityRetryAccepted(key) {
			m.clearPriorityRetry(key)
			continue
		}
		info, inMailbox, err := store.GetMuxObjectMetadataByID(ctx, key.id)
		if err != nil {
			var googleErr *GoogleAPIError
			if errors.As(err, &googleErr) && googleErr.Status == http.StatusNotFound {
				m.notePriorityRetryNotFound(key)
			} else {
				m.reportTerminalTransportError(ctx, err)
			}
			continue
		}
		if !inMailbox || info.ID != key.id || info.Name != key.name || !strings.HasPrefix(info.Name, prefix) {
			m.clearPriorityRetry(key)
			continue
		}
		meta, valid := parseMuxObjectInfo(info)
		if !valid || !meta.Priority {
			m.clearPriorityRetry(key)
			continue
		}
		m.resetPriorityRetryNotFound(key)
		m.enqueueMuxObject(ctx, meta)
		if m.priorityRetryAccepted(key) {
			m.clearPriorityRetry(key)
		}
	}
}

func (m *driveMux) notePriorityRetryNotFound(key muxPriorityRetryKey) {
	m.priorityListMu.Lock()
	state, exists := m.priorityRetryObjects[key]
	if exists {
		if state.notFoundCount >= 1 {
			delete(m.priorityRetryObjects, key)
		} else {
			state.notFoundCount = 1
			m.priorityRetryObjects[key] = state
		}
	}
	m.priorityListMu.Unlock()
}

func (m *driveMux) resetPriorityRetryNotFound(key muxPriorityRetryKey) {
	m.priorityListMu.Lock()
	state, exists := m.priorityRetryObjects[key]
	if exists && state.notFoundCount != 0 {
		state.notFoundCount = 0
		m.priorityRetryObjects[key] = state
	}
	m.priorityListMu.Unlock()
}

func (m *driveMux) clearPriorityRetry(key muxPriorityRetryKey) {
	m.priorityListMu.Lock()
	delete(m.priorityRetryObjects, key)
	m.priorityListMu.Unlock()
}

func (m *driveMux) hasListFreshPageTokenFor(mu *sync.Mutex, pageToken *string) bool {
	if m == nil || mu == nil || pageToken == nil {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	return strings.TrimSpace(*pageToken) != ""
}

func (m *driveMux) advanceListSince(infos []ObjectInfo) {
	if m == nil || len(infos) == 0 {
		return
	}
	next := m.nextListSince(infos)
	if next.IsZero() {
		return
	}
	m.listMu.Lock()
	if m.listSince.IsZero() || next.After(m.listSince) {
		m.listSince = next
	}
	m.listPageToken = ""
	m.listMu.Unlock()
}

func (m *driveMux) advanceListSinceFor(infos []ObjectInfo, mu *sync.Mutex, since *time.Time, pageToken *string) {
	if m == nil || len(infos) == 0 || mu == nil || since == nil || pageToken == nil {
		return
	}
	next := m.nextListSince(infos)
	if next.IsZero() {
		return
	}
	mu.Lock()
	if since.IsZero() || next.After(*since) {
		*since = next
	}
	*pageToken = ""
	if mu == &m.listMu {
		m.normalListScanSince = time.Time{}
	} else if mu == &m.priorityListMu {
		m.priorityListScanSince = time.Time{}
	}
	mu.Unlock()
}

func (m *driveMux) clearListPageTokenFor(mu *sync.Mutex, pageToken *string) {
	if m == nil || mu == nil || pageToken == nil {
		return
	}
	mu.Lock()
	*pageToken = ""
	if mu == &m.listMu {
		m.normalListScanSince = time.Time{}
	} else if mu == &m.priorityListMu {
		m.priorityListScanSince = time.Time{}
	}
	mu.Unlock()
}

func (m *driveMux) rewindListSinceForMetas(metas []muxObjectMeta) {
	m.rewindListSinceForMetasLocked(metas, &m.listMu, &m.listSince, &m.listPageToken)
}

func (m *driveMux) rewindReceiveListForMeta(meta muxObjectMeta) {
	metas := []muxObjectMeta{meta}
	m.rewindListSinceForMetasLocked(metas, &m.priorityListMu, &m.priorityListSince, &m.priorityListPageToken)
	m.rewindListSinceForMetasLocked(metas, &m.listMu, &m.listSince, &m.listPageToken)
}

func (m *driveMux) rewindListSinceForMetasLocked(metas []muxObjectMeta, mu *sync.Mutex, since *time.Time, pageToken *string) {
	if m == nil || len(metas) == 0 || mu == nil || since == nil || pageToken == nil {
		return
	}
	target := m.listSinceTargetForMetas(metas)
	mu.Lock()
	if mu == &m.priorityListMu && m.t != nil && m.t.AdaptiveMuxDiscovery {
		if m.priorityRetryObjects == nil {
			m.priorityRetryObjects = make(map[muxPriorityRetryKey]muxPriorityRetryState)
		}
		for _, meta := range metas {
			if meta.Priority && meta.Name != "" {
				key := muxPriorityRetryKey{name: meta.Name, id: meta.ID}
				if _, exists := m.priorityRetryObjects[key]; !exists {
					m.priorityRetryObjects[key] = muxPriorityRetryState{addedAt: time.Now(), addedPoll: m.adaptivePollSequence.Load()}
				}
			}
		}
	}
	if !target.IsZero() && (since.IsZero() || target.Before(*since)) {
		*since = target
	}
	*pageToken = ""
	if mu == &m.listMu {
		m.normalListScanSince = time.Time{}
	} else if mu == &m.priorityListMu {
		m.priorityListScanSince = time.Time{}
	}
	mu.Unlock()
}

func (m *driveMux) listSinceTargetForMetas(metas []muxObjectMeta) time.Time {
	var oldest time.Time
	for _, meta := range metas {
		if meta.Updated.IsZero() {
			continue
		}
		if oldest.IsZero() || meta.Updated.Before(oldest) {
			oldest = meta.Updated
		}
	}
	if oldest.IsZero() {
		return m.startedAt
	}
	target := oldest.Add(-muxRepairListLookback)
	if !m.startedAt.IsZero() && target.Before(m.startedAt) {
		return m.startedAt
	}
	return target
}

func (m *driveMux) nextListSince(infos []ObjectInfo) time.Time {
	var newest time.Time
	for _, info := range infos {
		updated := parseObjectUpdated(info)
		if updated.After(newest) {
			newest = updated
		}
	}
	if newest.IsZero() {
		return time.Time{}
	}
	next := newest.Add(-muxListLookback)
	if !m.startedAt.IsZero() && next.Before(m.startedAt) {
		next = m.startedAt
	}
	return next
}

func parseObjectUpdated(info ObjectInfo) time.Time {
	if strings.TrimSpace(info.Updated) == "" {
		return time.Time{}
	}
	updated, err := time.Parse(time.RFC3339Nano, info.Updated)
	if err != nil {
		return time.Time{}
	}
	return updated
}

func (m *driveMux) discoverySource() string {
	if _, ok := m.t.Data.(FreshListStore); ok {
		return "prefix_fast"
	}
	return "prefix"
}

func (m *driveMux) listMuxObjectsByPrefix(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	return m.t.Data.List(ctx, prefix)
}

func fairOrderMuxMetas(metas []muxObjectMeta) []muxObjectMeta {
	if len(metas) <= 1 {
		return metas
	}
	groups := map[muxStreamKey][]muxObjectMeta{}
	var keys []muxStreamKey
	seen := map[muxStreamKey]struct{}{}
	for _, meta := range metas {
		key := muxStreamKey{ClientID: meta.ClientID, RunID: meta.RunID, StreamID: meta.StreamID}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], meta)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ClientID != keys[j].ClientID {
			return keys[i].ClientID < keys[j].ClientID
		}
		if keys[i].RunID != keys[j].RunID {
			return keys[i].RunID < keys[j].RunID
		}
		return keys[i].StreamID < keys[j].StreamID
	})
	for _, key := range keys {
		items := groups[key]
		sort.Slice(items, func(i, j int) bool {
			if items[i].Lane != items[j].Lane {
				return items[i].Lane < items[j].Lane
			}
			return items[i].Seq < items[j].Seq
		})
		groups[key] = items
	}
	out := make([]muxObjectMeta, 0, len(metas))
	for len(out) < len(metas) {
		for _, key := range keys {
			items := groups[key]
			if len(items) == 0 {
				continue
			}
			out = append(out, items[0])
			groups[key] = items[1:]
		}
	}
	return out
}

func orderMuxMetas(metas []muxObjectMeta) []muxObjectMeta {
	if len(metas) <= 1 {
		return metas
	}
	var priority []muxObjectMeta
	var normal []muxObjectMeta
	for _, meta := range metas {
		if meta.Priority {
			priority = append(priority, meta)
		} else {
			normal = append(normal, meta)
		}
	}
	priority = fairOrderMuxMetasByTime(priority, true)
	normal = fairOrderMuxMetasByTime(normal, false)
	out := make([]muxObjectMeta, 0, len(metas))
	out = append(out, priority...)
	out = append(out, normal...)
	return out
}

func fairOrderMuxMetasByTime(metas []muxObjectMeta, newestFirst bool) []muxObjectMeta {
	if len(metas) <= 1 {
		return metas
	}
	groups := map[muxStreamKey][]muxObjectMeta{}
	var keys []muxStreamKey
	seen := map[muxStreamKey]struct{}{}
	for _, meta := range metas {
		key := muxStreamKey{ClientID: meta.ClientID, RunID: meta.RunID, StreamID: meta.StreamID}
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], meta)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ClientID != keys[j].ClientID {
			return keys[i].ClientID < keys[j].ClientID
		}
		if keys[i].RunID != keys[j].RunID {
			return keys[i].RunID < keys[j].RunID
		}
		return keys[i].StreamID < keys[j].StreamID
	})
	for _, key := range keys {
		items := groups[key]
		sort.Slice(items, func(i, j int) bool {
			if lessMuxObjectForStream(items[i], items[j]) {
				return true
			}
			if lessMuxObjectForStream(items[j], items[i]) {
				return false
			}
			if !items[i].Updated.IsZero() && !items[j].Updated.IsZero() && !items[i].Updated.Equal(items[j].Updated) {
				if newestFirst {
					return items[i].Updated.After(items[j].Updated)
				}
				return items[i].Updated.Before(items[j].Updated)
			}
			if items[i].Lane != items[j].Lane {
				return items[i].Lane < items[j].Lane
			}
			return items[i].Seq < items[j].Seq
		})
		groups[key] = items
	}
	out := make([]muxObjectMeta, 0, len(metas))
	for len(out) < len(metas) {
		for _, key := range keys {
			items := groups[key]
			if len(items) == 0 {
				continue
			}
			out = append(out, items[0])
			groups[key] = items[1:]
		}
	}
	return out
}

func lessMuxObjectForStream(a, b muxObjectMeta) bool {
	if a.FrameRangeKnown && b.FrameRangeKnown && a.FrameMinSeq != b.FrameMinSeq {
		return a.FrameMinSeq < b.FrameMinSeq
	}
	if a.FrameRangeKnown != b.FrameRangeKnown {
		return !a.FrameRangeKnown
	}
	return false
}

func (m *driveMux) receiveWorkerCounts() (int, int) {
	workers := m.t.downloadWorkerCount()
	if workers < 2 {
		return 0, 1
	}
	priority := workers / 3
	if priority < 4 {
		priority = 4
	}
	if priority > 8 {
		priority = 8
	}
	if priority >= workers {
		priority = workers - 1
	}
	normal := workers - priority
	if normal < 1 {
		normal = 1
	}
	return priority, normal
}

func (m *driveMux) enqueueMuxObject(ctx context.Context, meta muxObjectMeta) bool {
	if meta.Name == "" || !m.claimQueuedObject(meta) {
		return false
	}
	if meta.Priority {
		select {
		case m.recvUrgent <- meta:
			return true
		case <-ctx.Done():
			m.unclaimQueued(meta.Name)
			return false
		}
	}
	if m.enqueueNormalMuxObject(ctx, meta) {
		return true
	}
	if m.isClosedStream(meta.key()) {
		m.discardQueuedMuxObject(meta)
	} else {
		m.unclaimQueued(meta.Name)
	}
	return false
}

func (m *driveMux) runReceiveWorker(ctx context.Context, priorityOnly bool) {
	urgentBudget := muxNormalStreamInflight
	for {
		meta, ok := m.nextMuxObject(ctx, priorityOnly, &urgentBudget)
		if !ok {
			return
		}
		started := time.Now()
		meta, err := m.processMuxObjectWithRetry(ctx, meta)
		if !meta.Priority {
			m.finishNormalMuxObject(ctx, meta)
		}
		if err != nil {
			if meta.SlotLink != nil {
				// A virtual record has no Drive ID. Release its claim so the
				// already observed physical fallback can be processed without
				// relying on a priority-list cursor rewind.
				physical, overflow, overflowed := m.releaseFailedSlotClaim(meta.Name)
				m.logSlotShadowError(err)
				go m.closeSlotLink(meta.SlotLink)
				if overflowed {
					m.rewindReceiveListForMeta(overflow)
				}
				m.enqueueSlotPhysicalCandidates(ctx, physical)
				continue
			}
			if len(meta.SlotAlternates) > 0 && ctx.Err() == nil {
				m.unclaimQueued(meta.Name)
				if m.enqueueSlotPhysicalCandidates(ctx, meta.SlotAlternates) {
					continue
				}
			}
			if isDriveNotFound(err) {
				m.dropStaleMuxObject(ctx, meta, err)
				continue
			}
			if errors.Is(err, errGoogleResponseTooLarge) || errors.Is(err, errMuxObjectTooLarge) {
				m.failMuxObject(ctx, meta, err)
				continue
			}
			if meta.Attempts >= muxProcessMaxRetries {
				m.failMuxObject(ctx, meta, err)
				continue
			}
			if m.t.Logger != nil && ctx.Err() == nil {
				m.t.Logger.Printf("mux process requeue object=%s lane=%d seq=%d priority=%t attempt=%d error=%s", muxShortName(meta.Name), meta.Lane, meta.Seq, meta.Priority, meta.Attempts+1, errorSummary(err))
			}
			m.retryMuxObject(ctx, meta)
			continue
		}
		m.markSeenProcessed(meta)
		if ctx.Err() == nil {
			if receipts, ok := m.t.Data.(MuxProcessingReceiptStore); ok {
				if receiptErr := receipts.NoteMuxProcessed(meta.Name, meta.ID); receiptErr != nil && m.t.Logger != nil {
					// Processing already owns any side effects. A failed receipt
					// must never send this object through the receive path again.
					m.t.Logger.Printf("mux processing receipt failed object=%s error=%s", muxShortName(meta.Name), errorSummary(receiptErr))
				}
			}
		}
		if meta.SlotLink != nil {
			if err := meta.SlotLink.peer.markProcessed(meta.SlotSeq, meta.Name); err != nil {
				m.logSlotShadowError(err)
			} else {
				if m.t.Observe && m.t.Logger != nil {
					m.t.Logger.Printf("mux slot delivery receiver_processed role=%s slot_seq=%d lane=%d seq=%d record=%s", m.role, meta.SlotSeq, meta.Lane, meta.Seq, targetFingerprint(meta.Name))
				}
				select {
				case meta.SlotLink.ackWake <- struct{}{}:
				default:
				}
			}
		} else {
			m.enqueueCleanup(cleanupTask{name: meta.Name, id: meta.ID})
		}
		if m.t.Observe && m.t.Logger != nil {
			target, targetID := m.streamObserveTarget(meta.key())
			m.t.Logger.Printf("mux process role=%s direction=%s lane=%d seq=%d priority=%t stream=%016x target=%s target_id=%s plain_bytes=%d object=%s duration=%s", m.role, directionName(m.recvDir), meta.Lane, meta.Seq, meta.Priority, meta.StreamID, target, targetID, meta.PlainBytes, muxShortName(meta.Name), time.Since(started).Round(time.Millisecond))
		}
	}
}

func (m *driveMux) enqueueNormalMuxObject(ctx context.Context, meta muxObjectMeta) bool {
	key := meta.key()
	if m.isClosedStream(key) {
		return false
	}
	stream := m.streamByKey(key)
	m.recvNormalMu.Lock()
	if m.isClosedStream(key) {
		m.recvNormalMu.Unlock()
		return false
	}
	if !m.normalReceiveCanQueueLocked(key, meta) {
		m.recvNormalMu.Unlock()
		return false
	}
	items := append(m.recvNormalFlows[key], meta)
	sort.Slice(items, func(i, j int) bool {
		if lessMuxObjectForStream(items[i], items[j]) {
			return true
		}
		if lessMuxObjectForStream(items[j], items[i]) {
			return false
		}
		if items[i].Seq != items[j].Seq {
			return items[i].Seq < items[j].Seq
		}
		if items[i].Lane != items[j].Lane {
			return items[i].Lane < items[j].Lane
		}
		return items[i].Name < items[j].Name
	})
	m.recvNormalFlows[key] = items
	m.addNormalReceiveQueuedLocked(key, meta)
	canSchedule := m.normalReceiveCanScheduleLocked(key, items, stream)
	shouldSignal := canSchedule && !m.recvNormalSent[key]
	gapDecision := muxReceiveGapDecision{}
	var timedOutMetas []muxObjectMeta
	queued := len(items)
	if shouldSignal {
		delete(m.recvGaps, key)
		m.recvNormalSent[key] = true
	} else if !canSchedule {
		gapDecision = m.receiveGapDecisionLocked(key, items, stream)
		if gapDecision.timeout {
			timedOutMetas = m.removeQueuedNormalMuxObjectsLocked(key)
		}
	}
	m.recvNormalMu.Unlock()
	if m.handleReceiveGapDecision(ctx, key, gapDecision, queued, timedOutMetas) {
		return true
	}
	if !shouldSignal {
		return true
	}
	return m.signalNormalMuxObject(ctx, key)
}

func (m *driveMux) signalNormalMuxObject(ctx context.Context, key muxStreamKey) bool {
	select {
	case m.recvNormalReady <- key:
		return true
	case <-ctx.Done():
		return false
	}
}

func (m *driveMux) takeNormalMuxObject(ctx context.Context, key muxStreamKey) (muxObjectMeta, bool) {
	var shouldSignal bool
	closed := m.isClosedStream(key)
	stream := m.streamByKey(key)
	m.recvNormalMu.Lock()
	m.recvNormalSent[key] = false
	if closed {
		metas := m.removeQueuedNormalMuxObjectsLocked(key)
		m.recvNormalMu.Unlock()
		m.discardQueuedMuxObjects(metas)
		return muxObjectMeta{}, false
	}
	if m.recvNormalActive[key] >= muxNormalStreamInflight {
		m.recvNormalMu.Unlock()
		return muxObjectMeta{}, false
	}
	items := m.recvNormalFlows[key]
	if len(items) == 0 {
		delete(m.recvNormalFlows, key)
		if m.recvNormalActive[key] == 0 {
			delete(m.recvNormalActive, key)
			delete(m.recvNormalActiveBytes, key)
			delete(m.recvNormalSent, key)
			delete(m.recvGaps, key)
		}
		m.recvNormalMu.Unlock()
		return muxObjectMeta{}, false
	}
	if !m.normalReceiveCanScheduleLocked(key, items, stream) {
		active := m.recvNormalActive[key]
		activeBytes := m.recvNormalActiveBytes[key]
		gapDecision := m.receiveGapDecisionLocked(key, items, stream)
		var timedOutMetas []muxObjectMeta
		if gapDecision.timeout {
			timedOutMetas = m.removeQueuedNormalMuxObjectsLocked(key)
		}
		m.recvNormalMu.Unlock()
		m.handleReceiveGapDecision(ctx, key, gapDecision, len(items), timedOutMetas)
		if m.t != nil && m.t.Observe && m.t.Logger != nil {
			frames, bytes := m.normalReceiveBacklog(key)
			inbound := 0
			if stream != nil {
				inbound = len(stream.inbound)
			}
			m.t.Logger.Printf("mux receive paused role=%s stream=%016x pending_frames=%d pending_bytes=%d inbound_q=%d active=%d active_bytes=%d", m.role, key.StreamID, frames, bytes, inbound, active, activeBytes)
		}
		return muxObjectMeta{}, false
	}
	meta := items[0]
	if len(items) == 1 {
		delete(m.recvNormalFlows, key)
	} else {
		m.recvNormalFlows[key] = items[1:]
	}
	delete(m.recvGaps, key)
	m.removeNormalReceiveQueuedLocked(key, meta)
	if m.recvNormalActiveBytes == nil {
		m.recvNormalActiveBytes = map[muxStreamKey]int{}
	}
	m.recvNormalActive[key]++
	m.recvNormalActiveBytes[key] += meta.normalReceiveBytes()
	shouldSignal = len(m.recvNormalFlows[key]) > 0 && m.normalReceiveCanScheduleLocked(key, m.recvNormalFlows[key], stream) && !m.recvNormalSent[key]
	if shouldSignal {
		m.recvNormalSent[key] = true
	}
	active := m.recvNormalActive[key]
	activeBytes := m.recvNormalActiveBytes[key]
	queued := len(m.recvNormalFlows[key])
	m.recvNormalMu.Unlock()
	if m.t != nil && m.t.Observe && m.t.Logger != nil && (active == muxNormalStreamInflight || queued > 0) {
		m.t.Logger.Printf("mux receive window role=%s stream=%016x active=%d cap=%d active_bytes=%d byte_cap=%d queued=%d", m.role, key.StreamID, active, muxNormalStreamInflight, activeBytes, muxNormalStreamInflightBytes, queued)
	}
	if shouldSignal && !m.signalNormalMuxObject(ctx, key) {
		m.recvNormalMu.Lock()
		m.recvNormalSent[key] = false
		m.recvNormalMu.Unlock()
	}
	return meta, true
}

func (m *driveMux) finishNormalMuxObject(ctx context.Context, meta muxObjectMeta) {
	key := meta.key()
	stream := m.streamByKey(key)
	m.recvNormalMu.Lock()
	if active := m.recvNormalActive[key]; active > 1 {
		m.recvNormalActive[key] = active - 1
	} else {
		delete(m.recvNormalActive, key)
	}
	if activeBytes := m.recvNormalActiveBytes[key]; activeBytes > meta.normalReceiveBytes() {
		m.recvNormalActiveBytes[key] = activeBytes - meta.normalReceiveBytes()
	} else {
		delete(m.recvNormalActiveBytes, key)
	}
	items := m.recvNormalFlows[key]
	canSchedule := len(items) > 0 && m.normalReceiveCanScheduleLocked(key, items, stream)
	shouldSignal := canSchedule && !m.recvNormalSent[key]
	gapDecision := muxReceiveGapDecision{}
	var timedOutMetas []muxObjectMeta
	if shouldSignal {
		delete(m.recvGaps, key)
		m.recvNormalSent[key] = true
	} else if len(items) > 0 && !canSchedule {
		gapDecision = m.receiveGapDecisionLocked(key, items, stream)
		if gapDecision.timeout {
			timedOutMetas = m.removeQueuedNormalMuxObjectsLocked(key)
		}
	} else if len(items) == 0 && m.recvNormalActive[key] == 0 && !m.recvNormalSent[key] {
		delete(m.recvNormalFlows, key)
		delete(m.recvNormalActive, key)
		delete(m.recvNormalActiveBytes, key)
		delete(m.recvNormalSent, key)
		delete(m.recvGaps, key)
	}
	m.recvNormalMu.Unlock()
	if m.handleReceiveGapDecision(ctx, key, gapDecision, len(items), timedOutMetas) {
		return
	}
	if shouldSignal && !m.signalNormalMuxObject(ctx, key) {
		m.recvNormalMu.Lock()
		m.recvNormalSent[key] = false
		m.recvNormalMu.Unlock()
	}
}

func normalReceivePauseStateForStream(stream *muxStream) (bool, bool) {
	if stream == nil {
		return false, false
	}
	frames, bytes := stream.reassemblyBacklog()
	reassemblyPaused := frames >= muxStreamPauseFrames || bytes >= muxStreamPauseBytes
	inboundPaused := len(stream.inbound) >= muxStreamInboundPause || stream.deferredInboundCount.Load() > 0 || stream.recvWriterBacklog.Load()
	return reassemblyPaused, inboundPaused
}

func (m *driveMux) normalReceiveCanScheduleLocked(key muxStreamKey, items []muxObjectMeta, stream *muxStream) bool {
	if len(items) == 0 {
		return false
	}
	if !m.normalReceiveWindowAvailableLocked(key, items[0]) {
		return false
	}
	reassemblyPaused, inboundPaused := normalReceivePauseStateForStream(stream)
	if inboundPaused {
		return false
	}
	if stream != nil && items[0].FrameRangeKnown {
		expected := stream.expectedRecvSeq()
		if expected > 0 && expected < items[0].FrameMinSeq && m.recvNormalActive[key] == 0 {
			return false
		}
	}
	if !reassemblyPaused {
		return true
	}
	if m.recvNormalActive[key] > 0 {
		return false
	}
	if stream == nil || !items[0].FrameRangeKnown {
		return false
	}
	expected := stream.expectedRecvSeq()
	return items[0].FrameMinSeq <= expected && expected <= items[0].FrameMaxSeq
}

func (m *driveMux) receiveGapDecisionLocked(key muxStreamKey, items []muxObjectMeta, stream *muxStream) muxReceiveGapDecision {
	state, now := m.updateReceiveGapLocked(key, items, stream)
	if state.firstSeen.IsZero() {
		return muxReceiveGapDecision{}
	}
	age := now.Sub(state.firstSeen)
	frames, bytes := stream.reassemblyBacklog()
	decision := muxReceiveGapDecision{
		meta:          state.meta,
		expected:      state.expected,
		pendingFrames: frames,
		pendingBytes:  bytes,
		age:           age,
		repairCount:   state.repairCount,
	}
	if age >= muxReceiveGapTimeout {
		delete(m.recvGaps, key)
		decision.timeout = true
		return decision
	}
	if !state.lastRepair.IsZero() && now.Sub(state.lastRepair) < muxReceiveGapRepairInterval {
		return muxReceiveGapDecision{}
	}
	state.lastRepair = now
	state.repairCount++
	m.recvGaps[key] = state
	decision.repair = true
	decision.repairCount = state.repairCount
	return decision
}

func (m *driveMux) updateReceiveGapLocked(key muxStreamKey, items []muxObjectMeta, stream *muxStream) (muxReceiveGapState, time.Time) {
	if stream == nil || len(items) == 0 || !items[0].FrameRangeKnown {
		return muxReceiveGapState{}, time.Time{}
	}
	stream.mu.Lock()
	expected, writerBacklog := stream.recvExpected, stream.recvWriterBacklog.Load()
	stream.mu.Unlock()
	if writerBacklog || expected == 0 || expected >= items[0].FrameMinSeq {
		delete(m.recvGaps, key)
		return muxReceiveGapState{}, time.Time{}
	}
	if m.recvNormalActive[key] > 0 {
		return muxReceiveGapState{}, time.Time{}
	}
	now := time.Now()
	if m.recvGaps == nil {
		m.recvGaps = map[muxStreamKey]muxReceiveGapState{}
	}
	state := m.recvGaps[key]
	if state.firstSeen.IsZero() ||
		state.expected != expected ||
		state.nextMinSeq != items[0].FrameMinSeq ||
		state.nextMaxSeq != items[0].FrameMaxSeq {
		state = muxReceiveGapState{
			firstSeen:  now,
			meta:       items[0],
			expected:   expected,
			nextMinSeq: items[0].FrameMinSeq,
			nextMaxSeq: items[0].FrameMaxSeq,
		}
	} else {
		state.meta = items[0]
	}
	m.recvGaps[key] = state
	return state, now
}

func (m *driveMux) maintainReceiveGaps(ctx context.Context) bool {
	if m == nil {
		return false
	}
	type gapAction struct {
		key      muxStreamKey
		decision muxReceiveGapDecision
		queued   int
		metas    []muxObjectMeta
	}
	var actions []gapAction
	m.recvNormalMu.Lock()
	keys := make([]muxStreamKey, 0, len(m.recvGaps))
	for key := range m.recvGaps {
		keys = append(keys, key)
	}
	m.recvNormalMu.Unlock()
	for _, key := range keys {
		stream := m.streamByKey(key)
		m.recvNormalMu.Lock()
		items := m.recvNormalFlows[key]
		if len(items) == 0 {
			delete(m.recvGaps, key)
			m.recvNormalMu.Unlock()
			continue
		}
		if m.recvNormalActive[key] > 0 {
			m.recvNormalMu.Unlock()
			continue
		}
		queued := len(items)
		decision := m.receiveGapDecisionLocked(key, items, stream)
		if decision.timeout {
			actions = append(actions, gapAction{
				key:      key,
				decision: decision,
				queued:   queued,
				metas:    m.removeQueuedNormalMuxObjectsLocked(key),
			})
			m.recvNormalMu.Unlock()
			continue
		}
		if decision.repair {
			actions = append(actions, gapAction{
				key:      key,
				decision: decision,
				queued:   queued,
			})
		}
		m.recvNormalMu.Unlock()
	}
	for _, action := range actions {
		m.handleReceiveGapDecision(ctx, action.key, action.decision, action.queued, action.metas)
	}
	return len(actions) > 0
}

func (m *driveMux) handleReceiveGapDecision(ctx context.Context, key muxStreamKey, decision muxReceiveGapDecision, queued int, timedOutMetas []muxObjectMeta) bool {
	switch {
	case decision.timeout:
		m.discardQueuedMuxObjects(timedOutMetas)
		m.closeReceiveGapTimeout(ctx, key, decision, queued)
		return true
	case decision.repair:
		targeted := m.targetedReceiveGapRepair(ctx, key, decision)
		m.rewindReceiveListForMeta(decision.meta)
		m.logReceiveGapRepair(key, decision, queued, targeted)
		m.wakeReceiver()
		return true
	default:
		return false
	}
}

func (m *driveMux) targetedReceiveGapRepair(ctx context.Context, key muxStreamKey, decision muxReceiveGapDecision) int {
	if m == nil || m.t == nil || m.t.Data == nil || key.StreamID == 0 || !m.shouldTargetedGapRepair(decision) {
		return 0
	}
	since := m.receiveGapRepairSince(decision)
	enqueued, result := m.targetedStreamRepair(ctx, key, since)
	if m.t.Logger != nil && (m.t.Observe || enqueued > 0 || result.Truncated || result.Incomplete) {
		m.t.Logger.Printf("mux receive gap targeted_repair role=%s stream=%016x expected_frame=%d next_range=%d-%d repairs=%d since=%s max_pages=%d infos=%d enqueued=%d truncated=%t incomplete=%t", m.role, key.StreamID, decision.expected, decision.meta.FrameMinSeq, decision.meta.FrameMaxSeq, decision.repairCount, since.Format(time.RFC3339Nano), muxTargetedGapRepairPages, len(result.Objects), enqueued, result.Truncated, result.Incomplete)
	}
	return enqueued
}

func (m *driveMux) receiveGapRepairSince(decision muxReceiveGapDecision) time.Time {
	target := m.listSinceTargetForMetas([]muxObjectMeta{decision.meta})
	cursor := m.listFreshSince()
	if !cursor.IsZero() && (target.IsZero() || cursor.Before(target)) {
		target = cursor
	}
	if !m.startedAt.IsZero() && target.Before(m.startedAt) {
		return m.startedAt
	}
	return target
}

func (m *driveMux) targetedStreamRepair(ctx context.Context, key muxStreamKey, since time.Time) (int, ObjectListInfo) {
	return m.targetedStreamRepairContains(ctx, key, since, nil, muxTargetedGapRepairPages)
}

func (m *driveMux) targetedPriorityStreamRepair(ctx context.Context, key muxStreamKey, since time.Time) (int, ObjectListInfo) {
	return m.targetedStreamRepairContains(ctx, key, since, []string{"/p0/"}, muxFreshClassListPages)
}

func (m *driveMux) targetedStreamRepairContains(ctx context.Context, key muxStreamKey, since time.Time, extraContains []string, maxPages int) (int, ObjectListInfo) {
	if m == nil || m.t == nil || m.t.Data == nil || key.StreamID == 0 {
		return 0, ObjectListInfo{}
	}
	store, ok := m.t.Data.(FreshListContainsPageStatusStore)
	if !ok {
		return 0, ObjectListInfo{}
	}
	contains := []string{
		m.recvPrefix(),
		fmt.Sprintf("/%s/%s/", key.ClientID, key.RunID),
		fmt.Sprintf("%016x", key.StreamID),
	}
	contains = append(contains, extraContains...)
	result, err := store.ListFreshContainsPageStatus(ctx, contains, since, "", maxPages)
	if err != nil {
		if m.t.Logger != nil && ctx.Err() == nil {
			m.t.Logger.Printf("mux stream targeted_repair failed role=%s stream=%016x error=%s", m.role, key.StreamID, errorSummary(err))
		}
		return 0, ObjectListInfo{}
	}
	metas := make([]muxObjectMeta, 0, len(result.Objects))
	for _, info := range result.Objects {
		meta, ok := parseMuxObjectInfo(info)
		if !ok || meta.Name == "" || !muxMetaContainsStreamKey(meta, key) {
			continue
		}
		if !controlIsFresh(info, m.startedAt) || m.isKnownMuxObject(meta) {
			continue
		}
		metas = append(metas, meta)
	}
	metas = orderMuxMetas(metas)
	enqueued := 0
	for _, meta := range metas {
		if m.enqueueMuxObject(ctx, meta) {
			enqueued++
		}
	}
	return enqueued, result
}

func (m *driveMux) shouldTargetedGapRepair(decision muxReceiveGapDecision) bool {
	if decision.repairCount <= 0 {
		return false
	}
	if decision.repairCount <= muxTargetedGapRepairInitial {
		return true
	}
	return decision.repairCount%muxTargetedGapRepairEvery == 0
}

func muxMetaContainsStreamKey(meta muxObjectMeta, key muxStreamKey) bool {
	for _, candidate := range meta.streamKeys() {
		if candidate == key {
			return true
		}
	}
	return false
}

func (m *driveMux) logReceiveGapRepair(key muxStreamKey, decision muxReceiveGapDecision, queued int, targeted int) {
	if m == nil || m.t == nil || m.t.Logger == nil {
		return
	}
	m.t.Logger.Printf("mux receive gap repair role=%s stream=%016x expected_frame=%d next_range=%d-%d pending_frames=%d pending_bytes=%d queued=%d repairs=%d gap_age=%s targeted_enqueued=%d list_rewind=true", m.role, key.StreamID, decision.expected, decision.meta.FrameMinSeq, decision.meta.FrameMaxSeq, decision.pendingFrames, decision.pendingBytes, queued, decision.repairCount, decision.age.Round(time.Millisecond), targeted)
}

func (m *driveMux) closeReceiveGapTimeout(ctx context.Context, key muxStreamKey, decision muxReceiveGapDecision, queued int) {
	if m == nil {
		return
	}
	if m.t != nil && m.t.Logger != nil {
		m.t.Logger.Printf("mux receive gap timeout role=%s stream=%016x expected_frame=%d next_range=%d-%d pending_frames=%d pending_bytes=%d queued=%d repairs=%d gap_age=%s", m.role, key.StreamID, decision.expected, decision.meta.FrameMinSeq, decision.meta.FrameMaxSeq, decision.pendingFrames, decision.pendingBytes, queued, decision.repairCount, decision.age.Round(time.Millisecond))
	}
	m.terminalCloseStreamKey(ctx, key, "mux_receive_gap_timeout", []byte("mux_receive_gap_timeout"), true)
}

func (m *driveMux) normalReceiveCanQueueLocked(key muxStreamKey, meta muxObjectMeta) bool {
	bytes := meta.normalReceiveBytes()
	if bytes <= 0 {
		bytes = muxMinBatch
	}
	if m.recvNormalQueuedBytes == nil {
		m.recvNormalQueuedBytes = map[muxStreamKey]int{}
	}
	if m.recvNormalQueuedBytes[key]+bytes > muxNormalReceiveQueueBytes {
		return false
	}
	return m.recvNormalQueuedTotal+bytes <= muxNormalReceiveGlobalBytes
}

func (m *driveMux) addNormalReceiveQueuedLocked(key muxStreamKey, meta muxObjectMeta) {
	bytes := meta.normalReceiveBytes()
	if bytes <= 0 {
		bytes = muxMinBatch
	}
	if m.recvNormalQueuedBytes == nil {
		m.recvNormalQueuedBytes = map[muxStreamKey]int{}
	}
	m.recvNormalQueuedBytes[key] += bytes
	m.recvNormalQueuedTotal += bytes
}

func (m *driveMux) removeNormalReceiveQueuedLocked(key muxStreamKey, meta muxObjectMeta) {
	bytes := meta.normalReceiveBytes()
	if bytes <= 0 {
		bytes = muxMinBatch
	}
	if m.recvNormalQueuedBytes != nil {
		if remaining := m.recvNormalQueuedBytes[key] - bytes; remaining > 0 {
			m.recvNormalQueuedBytes[key] = remaining
		} else {
			delete(m.recvNormalQueuedBytes, key)
		}
	}
	m.recvNormalQueuedTotal -= bytes
	if m.recvNormalQueuedTotal < 0 {
		m.recvNormalQueuedTotal = 0
	}
}

func (m *driveMux) normalReceiveWindowAvailableLocked(key muxStreamKey, meta muxObjectMeta) bool {
	if m.recvNormalActive[key] >= muxNormalStreamInflight {
		return false
	}
	activeBytes := m.recvNormalActiveBytes[key]
	if activeBytes <= 0 {
		return true
	}
	return activeBytes+meta.normalReceiveBytes() <= muxNormalStreamInflightBytes
}

func (m *driveMux) normalReceiveBacklog(key muxStreamKey) (int, int) {
	stream := m.streamByKey(key)
	if stream == nil {
		return 0, 0
	}
	return stream.reassemblyBacklog()
}

func (m *driveMux) signalNormalMuxObjectIfReady(ctx context.Context, key muxStreamKey) {
	stream := m.streamByKey(key)
	m.recvNormalMu.Lock()
	items := m.recvNormalFlows[key]
	shouldSignal := len(items) > 0 && !m.recvNormalSent[key] && m.normalReceiveCanScheduleLocked(key, items, stream)
	wakeForGap := false
	if shouldSignal {
		m.recvNormalSent[key] = true
	} else if len(items) > 0 && !m.recvNormalSent[key] {
		// The writer may have drained all contiguous data, exposing a wire gap
		// without another object enqueue. Let the receive loop perform repair.
		_, tracked := m.recvGaps[key]
		state, _ := m.updateReceiveGapLocked(key, items, stream)
		wakeForGap = !tracked && !state.firstSeen.IsZero()
	}
	m.recvNormalMu.Unlock()
	if wakeForGap {
		m.wakeReceiver()
	}
	if shouldSignal && !m.signalNormalMuxObject(ctx, key) {
		m.recvNormalMu.Lock()
		m.recvNormalSent[key] = false
		m.recvNormalMu.Unlock()
	}
}

func (m *driveMux) processMuxObjectWithRetry(ctx context.Context, meta muxObjectMeta) (muxObjectMeta, error) {
	if meta.Priority {
		return meta, m.processMuxObject(ctx, meta)
	}
	for {
		err := m.processMuxObject(ctx, meta)
		if err == nil || ctx.Err() != nil || isDriveNotFound(err) || errors.Is(err, errGoogleResponseTooLarge) || errors.Is(err, errMuxObjectTooLarge) {
			return meta, err
		}
		meta.Attempts++
		if meta.Attempts >= muxProcessMaxRetries {
			if m.t.Logger != nil {
				m.t.Logger.Printf("mux process retry budget exhausted object=%s lane=%d seq=%d priority=%t attempts=%d error=%s", muxShortName(meta.Name), meta.Lane, meta.Seq, meta.Priority, meta.Attempts, errorSummary(err))
			}
			return meta, err
		}
		if m.t.Logger != nil {
			m.t.Logger.Printf("mux process retry object=%s lane=%d seq=%d priority=%t attempt=%d error=%s", muxShortName(meta.Name), meta.Lane, meta.Seq, meta.Priority, meta.Attempts, errorSummary(err))
		}
		delay := muxRetryDelay(meta.Attempts)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return meta, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m *driveMux) retryMuxObject(ctx context.Context, meta muxObjectMeta) {
	if ctx.Err() != nil {
		return
	}
	if meta.Attempts >= muxProcessMaxRetries {
		m.failMuxObject(ctx, meta, errors.New("mux process retry budget exhausted"))
		return
	}
	meta.Attempts++
	delay := muxRetryDelay(meta.Attempts)
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !m.requeueClaimedMuxObject(ctx, meta) {
			m.unclaimQueued(meta.Name)
		}
	}()
}

func (m *driveMux) failMuxObject(ctx context.Context, meta muxObjectMeta, err error) {
	if m == nil {
		return
	}
	if m.t != nil && m.t.Logger != nil && ctx.Err() == nil {
		m.t.Logger.Printf("mux process terminal failure object=%s lane=%d seq=%d priority=%t attempts=%d streams=%d stream=%016x error=%s", muxShortName(meta.Name), meta.Lane, meta.Seq, meta.Priority, meta.Attempts, len(meta.streamKeys()), meta.StreamID, errorSummary(err))
	}
	m.markSeen(meta.Name)
	m.enqueueCleanup(cleanupTask{name: meta.Name, id: meta.ID})
	for _, key := range meta.streamKeys() {
		m.terminalCloseStreamKey(ctx, key, "mux_process_failed", []byte("mux_process_failed"), true)
	}
}

func (m *driveMux) dropStaleMuxObject(ctx context.Context, meta muxObjectMeta, err error) {
	if m == nil {
		return
	}
	if m.t != nil && m.t.Logger != nil {
		m.t.Logger.Printf("mux process stale object=%s lane=%d seq=%d priority=%t attempts=%d error=%s", muxShortName(meta.Name), meta.Lane, meta.Seq, meta.Priority, meta.Attempts, errorSummary(err))
	}
	m.seenMu.Lock()
	_, processed := m.processed[meta.Name]
	m.markSeenLocked(meta.Name)
	m.seenMu.Unlock()
	if processed {
		// A late list can outlive cleanup of an object already delivered by
		// another physical copy. A missing duplicate must not reset its stream.
		return
	}
	for _, key := range meta.streamKeys() {
		m.terminalCloseStreamKey(ctx, key, "mux_stale_object", []byte("mux_stale_object"), true)
	}
}

func muxRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Duration(150*attempt*attempt) * time.Millisecond
	if delay > muxRetryDelayMax {
		return muxRetryDelayMax
	}
	return delay
}

func muxDriveAttemptTimeout(bytes int, priority bool, proxied bool) time.Duration {
	base := 20 * time.Second
	maximum := 30 * time.Second
	if priority {
		base = 6 * time.Second
		maximum = 10 * time.Second
	}
	if proxied {
		base *= 2
		maximum *= 2
	}
	if bytes < 0 {
		bytes = 0
	}
	mib := (bytes + (1024 * 1024) - 1) / (1024 * 1024)
	timeout := base + time.Duration(mib)*4*time.Second
	if timeout > maximum {
		return maximum
	}
	return timeout
}

func muxBatchPlainBytes(frames []muxFrame) int {
	bytes := 0
	for _, frame := range frames {
		bytes += encodedMuxFrameSize(frame)
	}
	return bytes
}

func muxBatchFrameSeqRange(frames []muxFrame) (uint64, uint64) {
	var minSeq uint64
	var maxSeq uint64
	for _, frame := range frames {
		if frame.Seq == 0 {
			continue
		}
		if minSeq == 0 || frame.Seq < minSeq {
			minSeq = frame.Seq
		}
		if frame.Seq > maxSeq {
			maxSeq = frame.Seq
		}
	}
	return minSeq, maxSeq
}

func muxBatchStreamIDs(frames []muxFrame) []uint64 {
	streamIDs := make([]uint64, 0, len(frames))
	seen := map[uint64]struct{}{}
	for _, frame := range frames {
		if frame.StreamID == 0 {
			continue
		}
		if _, ok := seen[frame.StreamID]; ok {
			continue
		}
		seen[frame.StreamID] = struct{}{}
		streamIDs = append(streamIDs, frame.StreamID)
	}
	return streamIDs
}

func (m *driveMux) requeueClaimedMuxObject(ctx context.Context, meta muxObjectMeta) bool {
	if meta.Priority {
		select {
		case m.recvUrgent <- meta:
			return true
		case <-ctx.Done():
			return false
		}
	}
	return m.enqueueNormalMuxObject(ctx, meta)
}

func (m *driveMux) nextMuxObject(ctx context.Context, priorityOnly bool, urgentBudget *int) (muxObjectMeta, bool) {
	if urgentBudget == nil {
		value := muxNormalStreamInflight
		urgentBudget = &value
	}
	for {
		if !priorityOnly && *urgentBudget <= 0 {
			select {
			case key := <-m.recvNormalReady:
				if meta, ok := m.takeNormalMuxObject(ctx, key); ok {
					*urgentBudget = muxNormalStreamInflight
					return meta, true
				}
			default:
			}
			*urgentBudget = muxNormalStreamInflight
		}

		select {
		case meta := <-m.recvUrgent:
			*urgentBudget = *urgentBudget - 1
			return meta, true
		default:
		}

		if priorityOnly {
			select {
			case <-ctx.Done():
				return muxObjectMeta{}, false
			case meta := <-m.recvUrgent:
				*urgentBudget = *urgentBudget - 1
				return meta, true
			}
		}

		select {
		case <-ctx.Done():
			return muxObjectMeta{}, false
		case meta := <-m.recvUrgent:
			*urgentBudget = *urgentBudget - 1
			return meta, true
		case key := <-m.recvNormalReady:
			if meta, ok := m.takeNormalMuxObject(ctx, key); ok {
				*urgentBudget = muxNormalStreamInflight
				return meta, true
			}
		}
	}
}

func (m *driveMux) enqueueCleanup(task cleanupTask) {
	if m == nil || m.t == nil || !m.t.CleanupProcessed || (task.name == "" && task.id == "") {
		return
	}
	select {
	case m.cleanupQueue <- task:
		if len(m.cleanupQueue) >= cap(m.cleanupQueue)/2 {
			m.requestCleanupKick()
		}
		return
	default:
	}
	m.requestCleanupKick()
	timer := time.NewTimer(cleanupEnqueueWait)
	defer timer.Stop()
	select {
	case m.cleanupQueue <- task:
		return
	case <-timer.C:
	}
	if m.t.Logger != nil {
		m.t.Logger.Printf("mux cleanup queue full object=%s forcing_direct_delete=true", muxShortName(task.name))
	}
	m.tryDirectOverflowCleanup(task)
}

func (m *driveMux) requestCleanupKick() {
	if m == nil || m.cleanupKick == nil {
		return
	}
	select {
	case m.cleanupKick <- struct{}{}:
	default:
	}
}

func (m *driveMux) tryDirectOverflowCleanup(task cleanupTask) {
	if m == nil || m.t == nil || m.cleanupOverflow == nil {
		return
	}
	select {
	case m.cleanupOverflow <- struct{}{}:
		go func() {
			defer func() { <-m.cleanupOverflow }()
			if m.t.deleteCleanupTask(context.Background(), task) {
				m.markCleanupProgress(1)
			}
		}()
	default:
		if m.t.Logger != nil {
			m.t.Logger.Printf("mux cleanup overflow workers busy object=%s dropped=true", muxShortName(task.name))
		}
	}
}

func cleanupRetryDelay(failedAttempts int) time.Duration {
	if failedAttempts < 1 {
		failedAttempts = 1
	}
	delay := cleanupRetryBaseDelay << (failedAttempts - 1)
	if delay > cleanupRetryMaxDelay {
		return cleanupRetryMaxDelay
	}
	return delay
}

func (m *driveMux) runCleanupLoop(ctx context.Context) {
	if m == nil || m.t == nil || !m.t.CleanupProcessed {
		return
	}
	sweepTicker := time.NewTicker(deferredCleanupDelay)
	defer sweepTicker.Stop()
	foregroundTicker := time.NewTicker(cleanupForegroundDeleteDelay)
	defer foregroundTicker.Stop()
	var tasks []cleanupRetryWork
	var retries []cleanupRetryWork
	var firstTaskAt time.Time
	rememberWork := func(work cleanupRetryWork) {
		if work.task.name == "" && work.task.id == "" {
			return
		}
		if len(tasks) == 0 {
			firstTaskAt = time.Now()
		}
		tasks = append(tasks, work)
	}
	rememberTask := func(task cleanupTask) { rememberWork(cleanupRetryWork{task: task}) }
	promoteRetries := func(now time.Time) bool {
		promoted := false
		remaining := retries[:0]
		for _, work := range retries {
			if !now.Before(work.readyAt) {
				rememberWork(work)
				promoted = true
			} else {
				remaining = append(remaining, work)
			}
		}
		retries = remaining
		return promoted
	}
	popTask := func() (cleanupRetryWork, bool) {
		if len(tasks) == 0 {
			return cleanupRetryWork{}, false
		}
		work := tasks[0]
		tasks[0] = cleanupRetryWork{}
		tasks = tasks[1:]
		if len(tasks) == 0 {
			firstTaskAt = time.Time{}
		}
		return work, true
	}
	cleanupAge := func(now time.Time) time.Duration {
		if firstTaskAt.IsZero() {
			return 0
		}
		return now.Sub(firstTaskAt)
	}
	foregroundDue := func(now time.Time) bool {
		if len(tasks) == 0 || !m.t.foregroundBusy() {
			return false
		}
		return len(tasks) >= cleanupForegroundPressureQueue || cleanupAge(now) >= cleanupMaxForegroundDelay
	}
	foregroundBatch := func() int {
		switch {
		case len(tasks) >= deferredCleanupFlushThreshold:
			return cleanupForegroundBatchMax
		case len(tasks) >= cleanupForegroundPressureQueue:
			return cleanupForegroundBatchMid
		default:
			return cleanupForegroundBatchMin
		}
	}
	deleteOne := func(deleteCtx context.Context) bool {
		work, ok := popTask()
		if !ok {
			return false
		}
		if m.t.deleteCleanupTask(deleteCtx, work.task) {
			m.markCleanupProgress(1)
		} else if ctx.Err() == nil {
			work.attempts++
			if work.attempts < cleanupRetryMaxAttempts && len(retries) < cleanupRetryQueueMax {
				delay := cleanupRetryDelay(work.attempts)
				work.readyAt = time.Now().Add(delay)
				retries = append(retries, work)
				if m.t.Logger != nil {
					m.t.Logger.Printf("mux cleanup delete retry object=%s attempt=%d delay=%s", muxShortName(work.task.name), work.attempts, delay)
				}
			} else if m.t.Logger != nil {
				m.t.Logger.Printf("mux cleanup delete abandoned object=%s attempts=%d retry_queue=%d", muxShortName(work.task.name), work.attempts, len(retries))
			}
		}
		return true
	}
	drainPendingQueue := func(limit int) {
		for limit != 0 {
			select {
			case task := <-m.cleanupQueue:
				rememberTask(task)
				if limit > 0 {
					limit--
				}
			default:
				return
			}
		}
	}
	deleteSome := func(deleteCtx context.Context, limit int) {
		for limit != 0 && len(tasks) > 0 {
			if !deleteOne(deleteCtx) {
				return
			}
			if limit > 0 {
				limit--
			}
		}
	}
	drainIdle := func() {
		for len(tasks) > 0 {
			if m.t.foregroundBusy() {
				return
			}
			if !deleteOne(ctx) {
				return
			}
			if cleanupIdleDeleteDelay <= 0 || len(tasks) == 0 {
				continue
			}
			timer := time.NewTimer(cleanupIdleDeleteDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case task := <-m.cleanupQueue:
			rememberTask(task)
			if len(tasks) >= deferredCleanupFlushThreshold && !m.t.foregroundBusy() {
				drainIdle()
			}
		case <-m.cleanupKick:
			promoteRetries(time.Now())
			drainPendingQueue(cleanupEmergencyDeleteBatch)
			deleteSome(ctx, cleanupEmergencyDeleteBatch)
		case <-foregroundTicker.C:
			promoted := promoteRetries(time.Now())
			if foregroundDue(time.Now()) {
				deleteSome(ctx, foregroundBatch())
			} else if promoted && !m.t.foregroundBusy() {
				deleteSome(ctx, cleanupForegroundBatchMin)
			}
		case <-sweepTicker.C:
			promoteRetries(time.Now())
			if len(tasks) == 0 {
				continue
			}
			if m.t.foregroundBusy() {
				if foregroundDue(time.Now()) {
					deleteSome(ctx, foregroundBatch())
				}
				continue
			}
			drainIdle()
		}
	}
}

func (m *driveMux) processMuxObject(ctx context.Context, meta muxObjectMeta) error {
	if meta.Lane < 0 || meta.Lane >= muxLaneCount {
		return fmt.Errorf("invalid mux lane %d", meta.Lane)
	}
	objectTransport := normalizeMuxTransport(meta.Transport)
	localTransport := normalizeMuxTransport(m.transport)
	if objectTransport != localTransport {
		return fmt.Errorf("mux peer transport %s does not match local %s; update both client and exit", objectTransport, localTransport)
	}
	aead, err := m.laneAEAD(localTransport, m.recvDir, meta.ClientID, meta.RunID, meta.Lane, meta.Epoch)
	if err != nil {
		return err
	}
	decodeFrames := func(sealed []byte) ([]muxFrame, error) {
		env, raw, err := OpenEnvelopeWithAEAD(aead, sealed)
		if err != nil {
			return nil, err
		}
		if env.Direction != m.recvDir || env.Sequence != meta.Seq || env.SessionID != m.t.SessionID {
			return nil, errors.New("mux envelope metadata mismatch")
		}
		return decodeMuxBatch(raw)
	}
	var sealed []byte
	if meta.SlotLink != nil {
		sealed = meta.SlotSealed
	} else {
		sealed, err = m.downloadMuxObject(ctx, meta)
		if err != nil {
			return err
		}
	}
	frames, err := decodeFrames(sealed)
	if err != nil && meta.SlotLink == nil && !meta.MetadataOnly && len(meta.InlineData) > 0 && len(meta.InlineData) <= muxInlineSealedMaxBytes {
		// The media copy remains authoritative if a description was damaged or
		// replaced. No frame has been delivered before authentication completes.
		meta.InlineData = nil
		sealed, downloadErr := m.downloadMuxObject(ctx, meta)
		if downloadErr != nil {
			return downloadErr
		}
		frames, err = decodeFrames(sealed)
	}
	if err != nil {
		return err
	}
	if meta.SlotLink != nil {
		stream := m.streamByKey(meta.key())
		if stream == nil || !stream.ready.Load() || m.isClosedStream(meta.key()) {
			return errors.New("metadata slot destination stream is not ready")
		}
	}
	// Claim OPENs before accepting any capability request. A duplicate OPEN
	// must not turn an existing legacy stream into a metadata-only sender.
	acceptedOpen := make(map[muxStreamKey]bool)
	if m.role == "exit" {
		for _, frame := range frames {
			if frame.Kind == muxFrameOpen {
				frame.ClientID, frame.RunID = meta.ClientID, meta.RunID
				if m.claimExitOpenFrame(ctx, frame) {
					acceptedOpen[frame.key()] = true
				}
			}
		}
	}
	// Capability frames are authenticated by the same AEAD as the OPEN and
	// reply data. Process them before starting the exit dial, so the first
	// response can use the new object type without an extra Drive file.
	for _, frame := range frames {
		if frame.Kind == muxFrameMetadataCapability {
			frame.ClientID, frame.RunID = meta.ClientID, meta.RunID
			if m.role == "exit" && !acceptedOpen[frame.key()] {
				continue
			}
			m.handleMetadataCapability(frame)
			if m.role == "exit" && m.t.MetadataSlotV1 && len(frame.Payload) >= 4 && (string(frame.Payload[:4]) == muxSlotCapabilityMagic || string(frame.Payload[:4]) == muxSlotDeliveryMagic) {
				// Exact-ID validation is opt-in I/O. Do it after this authenticated
				// OPEN continues through the normal immutable receive path.
				go m.handleSlotCapability(ctx, frame)
			} else {
				m.handleSlotCapability(ctx, frame)
			}
		}
	}
	for _, frame := range frames {
		if frame.Kind == muxFrameMetadataCapability {
			continue
		}
		frame.ClientID = meta.ClientID
		frame.RunID = meta.RunID
		frame.normalReceive = !meta.Priority
		if frame.Kind == muxFrameOpen && m.role == "exit" {
			if !acceptedOpen[frame.key()] {
				continue
			}
			delete(acceptedOpen, frame.key())
			go func(frame muxFrame) {
				m.openClaimedExitStream(ctx, frame)
			}(frame)
			continue
		}
		m.handleFrame(ctx, frame)
	}
	m.t.markActivity()
	if meta.SlotLink == nil {
		m.noteSlotFallbackProcessed(meta, sealed, frames)
	}
	return nil
}

func (m *driveMux) downloadMuxObject(ctx context.Context, meta muxObjectMeta) ([]byte, error) {
	if meta.MetadataOnly {
		if len(meta.InlineData) == 0 || len(meta.InlineData) > m.metadataOnlyLimit() {
			return nil, errors.New("metadata-only mux object has missing or invalid sealed description")
		}
		return bytes.Clone(meta.InlineData), nil
	}
	if len(meta.InlineData) > 0 && len(meta.InlineData) <= muxInlineSealedMaxBytes {
		return bytes.Clone(meta.InlineData), nil
	}
	if !meta.Priority {
		return m.downloadMuxObjectOnce(ctx, meta)
	}
	hedgeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var won atomic.Bool
	type result struct {
		sealed []byte
		err    error
	}
	results := make(chan result, 2)
	startAttempt := func() {
		go func() {
			sealed, err := m.downloadMuxObjectAttempt(hedgeCtx, meta, &won)
			results <- result{sealed: sealed, err: err}
		}()
	}
	attempts := 1
	completed := 0
	var firstErr error
	startAttempt()
	timer := time.NewTimer(muxPriorityDownloadHedge)
	defer timer.Stop()
	for completed < attempts {
		select {
		case res := <-results:
			completed++
			if res.err == nil {
				won.Store(true)
				cancel()
				return res.sealed, nil
			}
			if isDriveNotFound(res.err) {
				cancel()
				return nil, res.err
			}
			if firstErr == nil {
				firstErr = res.err
			}
			if attempts == 1 {
				attempts++
				startAttempt()
			}
		case <-timer.C:
			if attempts == 1 && m.t.canHedgeDownload() {
				attempts++
				startAttempt()
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if firstErr == nil {
		firstErr = errors.New("priority mux download failed")
	}
	return nil, firstErr
}

func (m *driveMux) downloadMuxObjectOnce(ctx context.Context, meta muxObjectMeta) ([]byte, error) {
	return m.downloadMuxObjectAttempt(ctx, meta, nil)
}

func (m *driveMux) downloadMuxObjectAttempt(ctx context.Context, meta muxObjectMeta, hedgeWon *atomic.Bool) ([]byte, error) {
	if store, ok := m.t.Data.(driveQuotaWaitStore); ok {
		if err := store.WaitForDriveQuota(ctx, "mux_download"); err != nil {
			return nil, err
		}
	}
	slotStarted := time.Now()
	release, err := m.t.acquireDownloadSlotBytes(ctx, meta.Priority)
	if err != nil {
		return nil, err
	}
	slotWait := time.Since(slotStarted)
	started := time.Now()
	opCtx, cancel := context.WithTimeout(ctx, muxDriveAttemptTimeout(meta.normalReceiveBytes(), meta.Priority, m.t.RouteProxy != ""))
	opCtx = withGoogleResponseLimitAtMost(opCtx, int64(muxMaxSealedBatch))
	var sealed []byte
	if meta.ID != "" {
		if store, ok := m.t.Data.(NormalObjectIDStore); ok && !meta.Priority && meta.PlainBytes >= driveUploadHedgeMinBytes {
			sealed, err = store.GetNormalByID(opCtx, meta.ID)
		} else if store, ok := m.t.Data.(ObjectIDStore); ok {
			sealed, err = store.GetByID(opCtx, meta.ID)
		} else {
			sealed, err = m.t.Data.Get(opCtx, meta.Name)
		}
	} else {
		sealed, err = m.t.Data.Get(opCtx, meta.Name)
	}
	if err == nil && len(sealed) > muxMaxSealedBatch {
		err = errMuxObjectTooLarge
		sealed = nil
	}
	duration := time.Since(started)
	cancel()
	releaseErr := err
	logErr := err
	if hedgeWon != nil && hedgeWon.Load() && err != nil {
		// A losing hedge is deliberately canceled after another attempt has
		// already returned the object. Do not train the limiter or logs from
		// that redundant attempt.
		releaseErr = nil
		logErr = nil
	}
	release(releaseErr, int64(len(sealed)))
	m.reportTerminalTransportError(ctx, logErr)
	if m.t.Observe && m.t.Logger != nil {
		target, targetID := m.streamObserveTarget(meta.key())
		m.t.Logger.Printf("mux download role=%s direction=%s lane=%d seq=%d priority=%t stream=%016x target=%s target_id=%s plain_bytes=%d sealed_bytes=%d slot_wait=%s get_duration=%s duration=%s object=%s error=%s", m.role, directionName(m.recvDir), meta.Lane, meta.Seq, meta.Priority, meta.StreamID, target, targetID, meta.PlainBytes, len(sealed), slotWait.Round(time.Millisecond), duration.Round(time.Millisecond), (slotWait + duration).Round(time.Millisecond), muxShortName(meta.Name), errorSummary(logErr))
	}
	return sealed, err
}

func (m *driveMux) handleFrame(ctx context.Context, frame muxFrame) {
	switch frame.Kind {
	case muxFrameOpen:
		if m.role == "exit" {
			m.openExitStream(ctx, frame)
		}
	case muxFrameData:
		stream := m.stream(frame)
		if stream == nil || !stream.ready.Load() {
			m.queuePendingFrame(ctx, frame)
			return
		}
		stream.acceptFrame(ctx, frame)
	case muxFrameFIN:
		if stream := m.stream(frame); stream != nil && stream.ready.Load() {
			stream.acceptFrame(ctx, frame)
		} else {
			m.queuePendingFrame(ctx, frame)
		}
	case muxFrameRST:
		if stream := m.stream(frame); stream != nil {
			stream.close()
		} else {
			m.handleRSTForMissingStream(ctx, frame.key())
		}
	}
}

func (m *driveMux) handleRSTForMissingStream(ctx context.Context, key muxStreamKey) {
	if m.isClosedStream(key) {
		if m.t != nil && m.t.Observe && m.t.Logger != nil {
			m.t.Logger.Printf("mux rst ignored role=%s stream=%016x reason=after_close", m.role, key.StreamID)
		}
		return
	}
	reason := "remote_rst_before_open"
	if m.isOpeningStream(key) {
		reason = "remote_rst_while_opening"
		m.terminalCloseStreamKey(ctx, key, reason, nil, false)
		return
	}
	if m.t != nil && m.t.Logger != nil && m.t.Observe {
		m.t.Logger.Printf("mux rst pending role=%s stream=%016x reason=before_open", m.role, key.StreamID)
	}
	m.queuePendingFrame(ctx, muxFrame{Kind: muxFrameRST, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID})
}

func (m *driveMux) queuePendingFrame(ctx context.Context, frame muxFrame) {
	if frame.Seq == 0 && frame.Kind != muxFrameRST {
		return
	}
	key := frame.key()
	bytes := pendingFrameBytes(frame)
	var overflow bool
	var overflowReason string
	var overflowKeys []muxStreamKey
	var pendingFrames int
	var pendingBytes int
	var globalBytes int
	m.pendingMu.Lock()
	// Keep the closed-stream check inside pendingMu. Closing a stream marks it
	// closed and then drops pending frames; checking before this lock could let
	// a late frame slip in after that final drop.
	if m.isClosedStream(key) {
		m.pendingMu.Unlock()
		return
	}
	if stream := m.streamByKey(key); stream != nil {
		if frame.Kind == muxFrameRST {
			m.pendingMu.Unlock()
			stream.close()
			return
		}
		if stream.ready.Load() {
			m.pendingMu.Unlock()
			stream.acceptFrame(ctx, frame)
			return
		}
	}
	if m.pending == nil {
		m.pending = map[muxStreamKey][]muxFrame{}
	}
	if m.pendingBytes == nil {
		m.pendingBytes = map[muxStreamKey]int{}
	}
	frames := m.pending[key]
	pendingFrames = len(frames)
	pendingBytes = m.pendingBytes[key]
	switch {
	case pendingFrames >= muxPendingFrameLimit || pendingBytes+bytes > muxPendingStreamBytes:
		overflow = true
		overflowReason = "stream"
		m.dropPendingFramesLocked(key)
		overflowKeys = []muxStreamKey{key}
	case m.pendingTotalBytes+m.reassemblyBytes+bytes > muxPendingGlobalBytes:
		overflow = true
		overflowReason = "global"
		// A global cap must not reset unrelated streams that were already
		// waiting for their OPEN. Reject the stream that attempted to grow
		// the full budget and release only its own pending frames.
		m.dropPendingFramesLocked(key)
		overflowKeys = []muxStreamKey{key}
	default:
		m.pending[key] = append(frames, frame)
		m.pendingBytes[key] = pendingBytes + bytes
		if m.pendingFirstSeen == nil {
			m.pendingFirstSeen = map[muxStreamKey]time.Time{}
		}
		if m.pendingLastRepair == nil {
			m.pendingLastRepair = map[muxStreamKey]time.Time{}
		}
		if m.pendingRepairs == nil {
			m.pendingRepairs = map[muxStreamKey]int{}
		}
		if m.pendingFirstSeen[key].IsZero() {
			m.pendingFirstSeen[key] = time.Now()
		}
		m.pendingTotalBytes += bytes
	}
	globalBytes = m.pendingTotalBytes
	m.pendingMu.Unlock()
	if !overflow {
		return
	}
	if m.t != nil && m.t.Logger != nil {
		m.t.Logger.Printf("mux pending overflow role=%s stream=%016x reason=%s pending_frames=%d pending_bytes=%d frame_bytes=%d global_bytes=%d closed_streams=%d", m.role, key.StreamID, overflowReason, pendingFrames, pendingBytes, bytes, globalBytes, len(overflowKeys))
	}
	for _, closeKey := range overflowKeys {
		m.terminalCloseStreamKey(ctx, closeKey, "mux_pending_overflow", []byte("mux_pending_overflow"), true)
	}
}

func (m *driveMux) dropPendingFrames(key muxStreamKey) {
	m.pendingMu.Lock()
	m.dropPendingFramesLocked(key)
	m.pendingMu.Unlock()
}

func (m *driveMux) dropPendingFramesLocked(key muxStreamKey) []muxFrame {
	frames := append([]muxFrame(nil), m.pending[key]...)
	if m.pending != nil {
		delete(m.pending, key)
	}
	if m.pendingBytes != nil {
		delete(m.pendingBytes, key)
	}
	if m.pendingFirstSeen != nil {
		delete(m.pendingFirstSeen, key)
	}
	if m.pendingLastRepair != nil {
		delete(m.pendingLastRepair, key)
	}
	if m.pendingRepairs != nil {
		delete(m.pendingRepairs, key)
	}
	for _, frame := range frames {
		m.pendingTotalBytes -= pendingFrameBytes(frame)
	}
	if m.pendingTotalBytes < 0 {
		m.pendingTotalBytes = 0
	}
	return frames
}

func (m *driveMux) maintainPendingOpens(ctx context.Context) bool {
	if m == nil || m.t == nil || m.t.Data == nil {
		return false
	}
	type action struct {
		key           muxStreamKey
		firstSeen     time.Time
		repairCount   int
		pendingFrames int
		pendingBytes  int
		timeout       bool
	}
	type snapshot struct {
		key           muxStreamKey
		firstSeen     time.Time
		lastRepair    time.Time
		repairCount   int
		pendingFrames int
		pendingBytes  int
	}
	now := time.Now()
	var snapshots []snapshot
	m.pendingMu.Lock()
	for key, frames := range m.pending {
		if len(frames) == 0 {
			continue
		}
		firstSeen := m.pendingFirstSeen[key]
		if firstSeen.IsZero() {
			firstSeen = now
			if m.pendingFirstSeen == nil {
				m.pendingFirstSeen = map[muxStreamKey]time.Time{}
			}
			m.pendingFirstSeen[key] = firstSeen
		}
		snapshots = append(snapshots, snapshot{
			key:           key,
			firstSeen:     firstSeen,
			lastRepair:    m.pendingLastRepair[key],
			repairCount:   m.pendingRepairs[key],
			pendingFrames: len(frames),
			pendingBytes:  m.pendingBytes[key],
		})
	}
	m.pendingMu.Unlock()
	sort.Slice(snapshots, func(i, j int) bool {
		if !snapshots[i].firstSeen.Equal(snapshots[j].firstSeen) {
			return snapshots[i].firstSeen.Before(snapshots[j].firstSeen)
		}
		if snapshots[i].key.ClientID != snapshots[j].key.ClientID {
			return snapshots[i].key.ClientID < snapshots[j].key.ClientID
		}
		if snapshots[i].key.RunID != snapshots[j].key.RunID {
			return snapshots[i].key.RunID < snapshots[j].key.RunID
		}
		return snapshots[i].key.StreamID < snapshots[j].key.StreamID
	})

	var actions []action
	repairsLeft := muxPendingOpenRepairBudget
	for _, snap := range snapshots {
		if m.streamByKey(snap.key) != nil || m.isClosedStream(snap.key) || m.isOpeningStream(snap.key) {
			continue
		}
		age := now.Sub(snap.firstSeen)
		if age >= muxReceiveGapTimeout {
			m.pendingMu.Lock()
			frames := m.pending[snap.key]
			if len(frames) == 0 {
				m.pendingMu.Unlock()
				continue
			}
			if m.pendingTimeoutAt.IsZero() || now.Sub(m.pendingTimeoutAt) >= muxPendingOpenRepairWindow {
				m.pendingTimeoutAt = now
				m.pendingTimeoutUsed = 0
			}
			if m.pendingTimeoutUsed >= muxPendingOpenTimeoutBudget {
				m.pendingMu.Unlock()
				continue
			}
			m.pendingTimeoutUsed++
			snap.pendingFrames = len(frames)
			snap.pendingBytes = m.pendingBytes[snap.key]
			m.pendingMu.Unlock()
			actions = append(actions, action{
				key:           snap.key,
				firstSeen:     snap.firstSeen,
				pendingFrames: snap.pendingFrames,
				pendingBytes:  snap.pendingBytes,
				timeout:       true,
			})
			continue
		}
		if age < muxPendingOpenRepairInitial || repairsLeft <= 0 {
			continue
		}
		interval := muxPendingOpenRepairIntervalFor(snap.repairCount)
		if !snap.lastRepair.IsZero() && now.Sub(snap.lastRepair) < interval {
			continue
		}
		m.pendingMu.Lock()
		frames := m.pending[snap.key]
		if len(frames) == 0 {
			m.pendingMu.Unlock()
			continue
		}
		if m.pendingLastRepair == nil {
			m.pendingLastRepair = map[muxStreamKey]time.Time{}
		}
		if m.pendingRepairs == nil {
			m.pendingRepairs = map[muxStreamKey]int{}
		}
		if m.pendingRepairAt.IsZero() || now.Sub(m.pendingRepairAt) >= muxPendingOpenRepairWindow {
			m.pendingRepairAt = now
			m.pendingRepairUsed = 0
		}
		if m.pendingRepairUsed >= muxPendingOpenRepairBudget {
			m.pendingMu.Unlock()
			continue
		}
		m.pendingRepairUsed++
		m.pendingLastRepair[snap.key] = now
		m.pendingRepairs[snap.key]++
		snap.repairCount = m.pendingRepairs[snap.key]
		snap.pendingFrames = len(frames)
		snap.pendingBytes = m.pendingBytes[snap.key]
		m.pendingMu.Unlock()
		repairsLeft--
		actions = append(actions, action{
			key:           snap.key,
			firstSeen:     snap.firstSeen,
			repairCount:   snap.repairCount,
			pendingFrames: snap.pendingFrames,
			pendingBytes:  snap.pendingBytes,
		})
	}
	for _, action := range actions {
		if m.streamByKey(action.key) != nil || m.isClosedStream(action.key) || m.isOpeningStream(action.key) {
			continue
		}
		if action.timeout {
			if m.t.Logger != nil {
				m.t.Logger.Printf("mux pending open timeout role=%s stream=%016x pending_frames=%d pending_bytes=%d age=%s", m.role, action.key.StreamID, action.pendingFrames, action.pendingBytes, time.Since(action.firstSeen).Round(time.Millisecond))
			}
			m.terminalCloseStreamKey(ctx, action.key, "mux_pending_open_timeout", []byte("mux_pending_open_timeout"), true)
			continue
		}
		since := m.startedAt
		enqueued, result := m.targetedPriorityStreamRepair(ctx, action.key, since)
		if m.t.Logger != nil && (m.t.Observe || enqueued > 0 || result.Truncated || result.Incomplete) {
			m.t.Logger.Printf("mux pending open repair role=%s stream=%016x repairs=%d pending_frames=%d pending_bytes=%d since=%s infos=%d enqueued=%d truncated=%t incomplete=%t", m.role, action.key.StreamID, action.repairCount, action.pendingFrames, action.pendingBytes, since.Format(time.RFC3339Nano), len(result.Objects), enqueued, result.Truncated, result.Incomplete)
		}
	}
	return len(actions) > 0
}

func muxPendingOpenRepairIntervalFor(repairs int) time.Duration {
	if repairs < muxTargetedGapRepairInitial {
		return muxPendingOpenRepairInterval
	}
	return muxPendingOpenRepairSlow
}

func (m *driveMux) flushPendingFrames(ctx context.Context, stream *muxStream) {
	m.pendingMu.Lock()
	stream.ready.Store(true)
	frames := m.dropPendingFramesLocked(stream.key())
	m.pendingMu.Unlock()
	if len(frames) == 0 {
		return
	}
	sort.Slice(frames, func(i, j int) bool {
		return frames[i].Seq < frames[j].Seq
	})
	for _, frame := range frames {
		stream.acceptFrame(ctx, frame)
	}
}

func pendingFrameBytes(frame muxFrame) int {
	bytes := encodedMuxFrameSize(frame)
	if bytes <= 0 {
		return muxFrameHeaderSize
	}
	return bytes
}

func (s *muxStream) acceptFrame(ctx context.Context, frame muxFrame) {
	if frame.Kind == muxFrameRST {
		s.close()
		return
	}
	if frame.Kind != muxFrameData && frame.Kind != muxFrameFIN {
		return
	}
	if frame.Seq == 0 || ctx.Err() != nil {
		return
	}

	s.deliverMu.Lock()
	s.mu.Lock()
	if _, exists := s.recvPending[frame.Seq]; exists || frame.Seq < s.recvExpected || s.recvFINQueued || s.isDone() {
		s.mu.Unlock()
		s.deliverMu.Unlock()
		return
	}

	var backpressure string
	switch {
	case frame.Seq != s.recvExpected || s.recvWriterBacklog.Load():
		// The writer owns contiguous backlog after handoff fills. New frames
		// must stay behind it even when some primary capacity becomes free.
		if !s.retainReceivedFrameLocked(frame) {
			backpressure = "mux_stream_reassembly_overflow"
		}
	case s.queueInboundLocked(receivedFrameData(frame)):
		s.takeReceivedFrameLocked(frame, false)
		backpressure = s.flushReceivedFramesLocked()
	case frame.normalReceive && s.retainReceivedFrameLocked(frame):
		s.wakeWriterForReceiveBacklogLocked()
	default:
		backpressure = "local_receiver_backpressure"
	}
	pendingFrames, pendingBytes := len(s.recvPending), s.recvPendingBytes
	resumeNormal := !s.recvFINQueued && !s.recvWriterBacklog.Load() &&
		pendingFrames < muxStreamPauseFrames && pendingBytes < muxStreamPauseBytes
	s.mu.Unlock()
	s.deliverMu.Unlock()
	if backpressure != "" {
		if s.close() && s.mux != nil {
			if s.mux.t != nil && s.mux.t.Logger != nil {
				logMessage := "mux local delivery overflow"
				if backpressure == "mux_stream_reassembly_overflow" {
					logMessage = "mux stream reassembly overflow"
				}
				s.mux.t.Logger.Printf("%s role=%s stream=%016x pending_frames=%d pending_bytes=%d", logMessage, s.mux.role, s.id, pendingFrames, pendingBytes)
			}
			s.mux.sendRSTBestEffort(ctx, s.key(), []byte(backpressure))
		}
		return
	}
	if resumeNormal && s.mux != nil {
		s.mux.signalNormalMuxObjectIfReady(ctx, s.key())
	}
}

func (s *muxStream) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func receivedFrameData(frame muxFrame) []byte {
	if frame.Kind == muxFrameFIN {
		return nil
	}
	return append([]byte(nil), frame.Payload...)
}

// Calls that mutate ordered receive state hold deliverMu and mu. Data still
// in reassembly has both per-stream and mux-wide credit before we keep it.
func (s *muxStream) retainReceivedFrameLocked(frame muxFrame) bool {
	if len(s.recvPending) >= muxStreamPendingFrames || s.recvPendingBytes+len(frame.Payload) > muxStreamPendingBytes {
		return false
	}
	if s.mux != nil {
		bytes := pendingFrameBytes(frame)
		if !s.mux.reserveReassemblyCredit(bytes) {
			return false
		}
		s.recvPendingCredit.frames++
		s.recvPendingCredit.bytes += bytes
		frame.recvCredit = true
	}
	s.recvPending[frame.Seq] = frame
	s.recvPendingBytes += len(frame.Payload)
	return true
}

func (s *muxStream) takeReceivedFrameLocked(frame muxFrame, fromPending bool) {
	if fromPending {
		delete(s.recvPending, frame.Seq)
		s.recvPendingBytes -= len(frame.Payload)
		if frame.recvCredit {
			credit := muxBufferedBudget{frames: 1, bytes: pendingFrameBytes(frame)}
			s.recvPendingCredit.frames--
			s.recvPendingCredit.bytes -= credit.bytes
			s.mux.releaseReassemblyCredit(credit)
		}
	}
	s.recvExpected++
	if frame.Kind == muxFrameFIN {
		s.recvFINQueued = true
		s.clearReceivedFramesLocked()
	} else if s.recvWriterBacklog.Load() {
		_, contiguous := s.recvPending[s.recvExpected]
		s.recvWriterBacklog.Store(contiguous)
	}
}

func (s *muxStream) clearReceivedFramesLocked() {
	if s.mux != nil && s.recvPendingCredit.frames != 0 {
		s.mux.releaseReassemblyCredit(s.recvPendingCredit)
	}
	clear(s.recvPending)
	s.recvPendingBytes = 0
	s.recvPendingCredit = muxBufferedBudget{}
	s.recvWriterBacklog.Store(false)
}

func (s *muxStream) flushReceivedFramesLocked() string {
	for !s.recvFINQueued {
		frame, ok := s.recvPending[s.recvExpected]
		if !ok {
			break
		}
		if !s.queueInboundLocked(receivedFrameData(frame)) {
			if !frame.normalReceive {
				return "local_receiver_backpressure"
			}
			s.wakeWriterForReceiveBacklogLocked()
			break
		}
		s.takeReceivedFrameLocked(frame, true)
	}
	return ""
}

func (s *muxStream) wakeWriterForReceiveBacklogLocked() {
	s.recvWriterBacklog.Store(true)
	select {
	case s.deferredWake <- struct{}{}:
	default:
	}
}

func (m *driveMux) reserveReassemblyCredit(bytes int) bool {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	if m.reassemblyFrames >= muxReceiveQueue || m.pendingTotalBytes+m.reassemblyBytes+bytes > muxPendingGlobalBytes {
		return false
	}
	m.reassemblyFrames++
	m.reassemblyBytes += bytes
	return true
}

func (m *driveMux) releaseReassemblyCredit(credit muxBufferedBudget) {
	m.pendingMu.Lock()
	m.reassemblyFrames -= credit.frames
	m.reassemblyBytes -= credit.bytes
	m.pendingMu.Unlock()
}

// queueInboundLocked does not wait for a local socket. The channel holds the
// oldest frames; the per-stream writer drains a finite deferred tail before
// accepting later frames. Caller holds deliverMu.
func (s *muxStream) queueInboundLocked(data []byte) bool {
	if len(s.deferredInbound) == 0 {
		if s.mux == nil || s.mux.reserveInboundBudget(s, len(data)) {
			select {
			case s.inbound <- data:
				return true
			default:
				if s.mux != nil {
					s.mux.releaseInboundBudget(s, len(data))
				}
			}
		}
	}
	if len(s.deferredInbound) >= muxStreamDeferredFrames || s.deferredInboundBytes+len(data) > muxStreamDeferredBytes {
		return false
	}
	if s.mux != nil && !s.mux.reserveDeferredBudget(s, len(data)) {
		return false
	}
	s.deferredInbound = append(s.deferredInbound, data)
	s.deferredInboundBytes += len(data)
	s.deferredInboundCount.Add(1)
	select {
	case s.deferredWake <- struct{}{}:
	default:
	}
	return true
}

func (m *driveMux) reserveInboundBudget(stream *muxStream, bytes int) bool {
	m.inboundBudgetMu.Lock()
	defer m.inboundBudgetMu.Unlock()
	select {
	case <-stream.done:
		return false
	default:
	}
	if m.inboundBudgetFrames >= muxGlobalInboundFrames || m.inboundBudgetBytes+bytes > muxGlobalInboundBytes {
		return false
	}
	if m.inboundByStream == nil {
		m.inboundByStream = make(map[*muxStream]muxBufferedBudget)
	}
	used := m.inboundByStream[stream]
	used.frames++
	used.bytes += bytes
	m.inboundByStream[stream] = used
	m.inboundBudgetFrames++
	m.inboundBudgetBytes += bytes
	return true
}

func (m *driveMux) releaseInboundBudget(stream *muxStream, bytes int) {
	m.inboundBudgetMu.Lock()
	defer m.inboundBudgetMu.Unlock()
	used := m.inboundByStream[stream]
	if used.frames == 0 {
		return
	}
	used.frames--
	used.bytes -= bytes
	m.inboundBudgetFrames--
	m.inboundBudgetBytes -= bytes
	if used.frames == 0 {
		delete(m.inboundByStream, stream)
	} else {
		m.inboundByStream[stream] = used
	}
}

func (m *driveMux) releaseAllInboundBudget(stream *muxStream) {
	m.inboundBudgetMu.Lock()
	defer m.inboundBudgetMu.Unlock()
	used := m.inboundByStream[stream]
	delete(m.inboundByStream, stream)
	m.inboundBudgetFrames -= used.frames
	m.inboundBudgetBytes -= used.bytes
}

// The normal receive queue's byte cap ends when an object is delivered. Keep
// the additional per-stream deferred tails bounded across all streams too.
// Calls from queueInboundLocked and nextInbound hold the stream's deliverMu.
func (m *driveMux) reserveDeferredBudget(stream *muxStream, bytes int) bool {
	m.deferredBudgetMu.Lock()
	defer m.deferredBudgetMu.Unlock()
	select {
	case <-stream.done:
		return false
	default:
	}
	if m.deferredBudgetFrames >= muxGlobalDeferredFrames || m.deferredBudgetBytes+bytes > muxGlobalDeferredBytes {
		return false
	}
	if m.deferredByStream == nil {
		m.deferredByStream = make(map[*muxStream]muxBufferedBudget)
	}
	used := m.deferredByStream[stream]
	used.frames++
	used.bytes += bytes
	m.deferredByStream[stream] = used
	m.deferredBudgetFrames++
	m.deferredBudgetBytes += bytes
	return true
}

func (m *driveMux) releaseDeferredBudget(stream *muxStream, bytes int) {
	m.deferredBudgetMu.Lock()
	defer m.deferredBudgetMu.Unlock()
	used := m.deferredByStream[stream]
	if used.frames == 0 {
		return
	}
	used.frames--
	used.bytes -= bytes
	m.deferredBudgetFrames--
	m.deferredBudgetBytes -= bytes
	if used.frames == 0 {
		delete(m.deferredByStream, stream)
	} else {
		m.deferredByStream[stream] = used
	}
}

func (m *driveMux) releaseAllDeferredBudget(stream *muxStream) {
	m.deferredBudgetMu.Lock()
	defer m.deferredBudgetMu.Unlock()
	used := m.deferredByStream[stream]
	delete(m.deferredByStream, stream)
	m.deferredBudgetFrames -= used.frames
	m.deferredBudgetBytes -= used.bytes
}

func (s *muxStream) reassemblyBacklog() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.recvPending), s.recvPendingBytes
}

func (s *muxStream) expectedRecvSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recvExpected
}

func (m *driveMux) isKnown(name string) bool {
	m.seenMu.Lock()
	defer m.seenMu.Unlock()
	if _, ok := m.seen[name]; ok {
		return true
	}
	if _, ok := m.slotDigestLocked(name); ok {
		return true
	}
	_, ok := m.queued[name]
	return ok
}

func (m *driveMux) isKnownMuxObject(meta muxObjectMeta) bool {
	m.seenMu.Lock()
	_, seen := m.seen[meta.Name]
	_, queued := m.queued[meta.Name]
	claim, slotDelivered := m.slotDigestLocked(meta.Name)
	known := seen || queued || slotDelivered
	retain := true
	if queued {
		retain = m.rememberQueuedPhysicalLocked(meta)
	}
	duplicate := known && retain && m.noteKnownObjectIDLocked(meta.Name, meta.ID)
	_, processed := m.processed[meta.Name]
	processed = processed || slotDelivered
	m.seenMu.Unlock()
	if duplicate && processed {
		if slotDelivered {
			m.verifySlotDuplicateAsync(meta, claim.digest)
		} else {
			// A retried priority POST can create another Drive ID with the same
			// encrypted mux name. Ignore its frames but remove that exact file.
			m.enqueueCleanup(cleanupTask{name: meta.Name, id: meta.ID})
		}
	}
	return known
}

func (m *driveMux) noteKnownObjectIDLocked(name, id string) bool {
	if id == "" {
		return false
	}
	if m.knownIDs == nil {
		m.knownIDs = map[string]map[string]struct{}{}
	}
	ids := m.knownIDs[name]
	if ids == nil {
		m.knownIDs[name] = map[string]struct{}{id: {}}
		return true
	}
	if _, exists := ids[id]; exists {
		return false
	}
	ids[id] = struct{}{}
	return true
}

func (m *driveMux) claimQueued(name string) bool {
	return m.claimQueuedObject(muxObjectMeta{Name: name})
}

func (m *driveMux) claimQueuedObject(meta muxObjectMeta) bool {
	m.seenMu.Lock()
	_, seen := m.seen[meta.Name]
	_, queued := m.queued[meta.Name]
	claim, slotDelivered := m.slotDigestLocked(meta.Name)
	if seen || queued || slotDelivered {
		retain := true
		if queued {
			retain = m.rememberQueuedPhysicalLocked(meta)
		}
		duplicate := retain && m.noteKnownObjectIDLocked(meta.Name, meta.ID)
		_, processed := m.processed[meta.Name]
		processed = processed || slotDelivered
		m.seenMu.Unlock()
		if duplicate && processed {
			if slotDelivered {
				m.verifySlotDuplicateAsync(meta, claim.digest)
			} else {
				m.enqueueCleanup(cleanupTask{name: meta.Name, id: meta.ID})
			}
		}
		return false
	}
	if m.queued == nil {
		m.queued = map[string]struct{}{}
	}
	m.queued[meta.Name] = struct{}{}
	if meta.SlotLink != nil {
		if m.queuedSlot == nil {
			m.queuedSlot = make(map[string]struct{})
		}
		m.queuedSlot[meta.Name] = struct{}{}
	}
	if meta.ID != "" {
		if m.knownIDs == nil {
			m.knownIDs = map[string]map[string]struct{}{}
		}
		m.knownIDs[meta.Name] = map[string]struct{}{meta.ID: {}}
		if m.primaryIDs == nil {
			m.primaryIDs = map[string]string{}
		}
		m.primaryIDs[meta.Name] = meta.ID
	}
	m.seenMu.Unlock()
	return true
}

func (m *driveMux) unclaimQueued(name string) {
	m.seenMu.Lock()
	defer m.seenMu.Unlock()
	delete(m.queued, name)
	delete(m.queuedSlot, name)
	delete(m.deferredPhysical, name)
	delete(m.deferredOverflow, name)
	if _, seen := m.seen[name]; !seen {
		delete(m.knownIDs, name)
		delete(m.primaryIDs, name)
	}
}

func (m *driveMux) rememberQueuedPhysicalLocked(meta muxObjectMeta) bool {
	if meta.SlotLink != nil {
		return true
	}
	if _, ok := m.queuedSlot[meta.Name]; !ok {
		return true
	}
	if meta.ID == "" {
		m.rememberDeferredOverflowLocked(meta)
		return false
	}
	if m.deferredPhysical == nil {
		m.deferredPhysical = make(map[string]map[string]muxObjectMeta)
	}
	byID := m.deferredPhysical[meta.Name]
	if byID == nil {
		byID = make(map[string]muxObjectMeta)
		m.deferredPhysical[meta.Name] = byID
	}
	if _, exists := byID[meta.ID]; exists {
		return true
	}
	if len(byID) >= muxSlotDeferredPhysicalMax {
		m.rememberDeferredOverflowLocked(meta)
		return false
	}
	byID[meta.ID] = meta
	return true
}

func (m *driveMux) rememberDeferredOverflowLocked(meta muxObjectMeta) {
	if m.deferredOverflow == nil {
		m.deferredOverflow = make(map[string]muxObjectMeta)
	}
	old, exists := m.deferredOverflow[meta.Name]
	if !exists || (!meta.Updated.IsZero() && (old.Updated.IsZero() || meta.Updated.Before(old.Updated))) {
		m.deferredOverflow[meta.Name] = meta
	}
}

func (m *driveMux) releaseFailedSlotClaim(name string) ([]muxObjectMeta, muxObjectMeta, bool) {
	m.seenMu.Lock()
	deferred := m.deferredPhysical[name]
	physical := make([]muxObjectMeta, 0, len(deferred))
	for _, meta := range deferred {
		physical = append(physical, meta)
	}
	sort.Slice(physical, func(i, j int) bool { return physical[i].ID < physical[j].ID })
	overflow, overflowed := m.deferredOverflow[name]
	delete(m.queued, name)
	delete(m.queuedSlot, name)
	delete(m.deferredPhysical, name)
	delete(m.deferredOverflow, name)
	delete(m.knownIDs, name)
	delete(m.primaryIDs, name)
	m.seenMu.Unlock()
	return physical, overflow, overflowed
}

func (m *driveMux) enqueueSlotPhysicalCandidates(ctx context.Context, physical []muxObjectMeta) bool {
	if len(physical) == 0 {
		return false
	}
	candidate := physical[0]
	candidate.SlotAlternates = append([]muxObjectMeta(nil), physical[1:]...)
	if !m.enqueueMuxObject(ctx, candidate) {
		return false
	}
	m.seenMu.Lock()
	for _, alternate := range physical[1:] {
		m.noteKnownObjectIDLocked(candidate.Name, alternate.ID)
	}
	m.seenMu.Unlock()
	return true
}

func (m *driveMux) markSeen(name string) {
	m.seenMu.Lock()
	defer m.seenMu.Unlock()
	m.markSeenLocked(name)
}

func (m *driveMux) markSeenProcessed(meta muxObjectMeta) {
	m.seenMu.Lock()
	if m.processed == nil {
		m.processed = map[string]struct{}{}
	}
	m.processed[meta.Name] = struct{}{}
	if meta.SlotLink != nil {
		m.rememberSlotDigestLocked(meta.Name, metadataSlotRecordDigest(metadataSlotRecord{MuxName: meta.Name, MuxSealed: meta.SlotSealed}))
	}
	if m.primaryIDs == nil {
		m.primaryIDs = map[string]string{}
	}
	if m.primaryIDs[meta.Name] == "" {
		m.primaryIDs[meta.Name] = meta.ID
	}
	deferred := m.deferredPhysical[meta.Name]
	overflow, overflowed := m.deferredOverflow[meta.Name]
	m.markSeenLocked(meta.Name)
	var duplicates []string
	claim, slotDelivered := m.slotDigestLocked(meta.Name)
	for id := range m.knownIDs[meta.Name] {
		if meta.SlotLink != nil || id != m.primaryIDs[meta.Name] {
			duplicates = append(duplicates, id)
		}
	}
	m.seenMu.Unlock()
	if overflowed {
		m.rewindReceiveListForMeta(overflow)
	}
	for _, id := range duplicates {
		if slotDelivered {
			physical, ok := deferred[id]
			if !ok {
				physical = meta
				physical.ID = id
				physical.SlotLink = nil
				physical.SlotSealed = nil
			}
			m.verifySlotDuplicateAsync(physical, claim.digest)
		} else {
			m.enqueueCleanup(cleanupTask{name: meta.Name, id: id})
		}
	}
}

// The virtual identity cache outlives the 200,000-entry mux discovery set.
// Late immutable copies are verified before exact-ID cleanup. After this
// bounded retention window, DATA/FIN stream sequence checks still suppress
// application replay when an old physical copy is rediscovered.
func (m *driveMux) slotDigestLocked(name string) (muxSlotDigestClaim, bool) {
	claim, ok := m.slotDigests[name]
	if ok && time.Now().After(claim.expires) {
		delete(m.slotDigests, name)
		return muxSlotDigestClaim{}, false
	}
	return claim, ok
}

func (m *driveMux) rememberSlotDigestLocked(name string, digest [32]byte) {
	if existing, ok := m.slotDigestLocked(name); ok {
		if existing.digest == digest {
			return
		}
		// Preserve the first processed identity for any later physical copy.
		return
	}
	if m.slotDigests == nil {
		m.slotDigests = make(map[string]muxSlotDigestClaim)
	}
	now := time.Now()
	expires := now.Add(muxSlotDigestRetention)
	m.slotDigests[name] = muxSlotDigestClaim{digest: digest, expires: expires}
	m.slotDigestOrder = append(m.slotDigestOrder, muxSlotDigestOrderEntry{name: name, expires: expires})
	for len(m.slotDigestOrder) > 0 && (len(m.slotDigestOrder) > muxSlotDigestMax || now.After(m.slotDigestOrder[0].expires)) {
		oldest := m.slotDigestOrder[0]
		m.slotDigestOrder[0] = muxSlotDigestOrderEntry{}
		m.slotDigestOrder = m.slotDigestOrder[1:]
		if current, ok := m.slotDigests[oldest.name]; ok && current.expires.Equal(oldest.expires) {
			delete(m.slotDigests, oldest.name)
		}
	}
}

func (m *driveMux) markSeenLocked(name string) {
	if m.seen == nil {
		m.seen = map[string]struct{}{}
	}
	// Tests and older callers may seed seen directly. Rebuild ordering once
	// before the next insertion so incremental eviction remains bounded.
	if len(m.seenOrder)-m.seenHead != len(m.seen) {
		m.seenOrder = m.seenOrder[:0]
		m.seenHead = 0
		for old := range m.seen {
			m.seenOrder = append(m.seenOrder, old)
		}
	}
	delete(m.queued, name)
	delete(m.queuedSlot, name)
	delete(m.deferredPhysical, name)
	delete(m.deferredOverflow, name)
	if _, exists := m.seen[name]; !exists {
		m.seenOrder = append(m.seenOrder, name)
	}
	m.seen[name] = struct{}{}
	if len(m.seen) > 200000 {
		for len(m.seen) > 200000 && m.seenHead < len(m.seenOrder) {
			old := m.seenOrder[m.seenHead]
			m.seenOrder[m.seenHead] = ""
			m.seenHead++
			delete(m.seen, old)
			delete(m.processed, old)
			delete(m.knownIDs, old)
			delete(m.primaryIDs, old)
		}
		if m.seenHead > 4096 && m.seenHead*2 >= len(m.seenOrder) {
			remaining := len(m.seenOrder) - m.seenHead
			copy(m.seenOrder, m.seenOrder[m.seenHead:])
			clear(m.seenOrder[remaining:])
			m.seenOrder = m.seenOrder[:remaining]
			m.seenHead = 0
		}
	}
}

func isDrivePageTokenRejected(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return (strings.Contains(text, "pagetoken") || strings.Contains(text, "page token")) &&
		(strings.Contains(text, "invalid") || strings.Contains(text, "rejected") || strings.Contains(text, "expired"))
}

// A socket reader needs a buffer while blocked in Read. Only streams that
// actually send a full small buffer may claim a large one. Idle readers return
// that claim so a long-lived quiet connection cannot hoard bulk capacity.
type muxSocketReadBuffer struct {
	mux         *driveMux
	small       []byte
	data        []byte
	largeBytes  int
	idleTimeout time.Duration
}

func newMuxSocketReadBuffer(m *driveMux) *muxSocketReadBuffer {
	small := make([]byte, muxSmallReadBuffer)
	return &muxSocketReadBuffer{mux: m, small: small, data: small, idleTimeout: muxLargeReadIdleTimeout}
}

func (b *muxSocketReadBuffer) read(conn net.Conn, forceBulk func() bool) ([]byte, error) {
	for {
		if b.largeBytes > 0 {
			if err := conn.SetReadDeadline(time.Now().Add(b.idleTimeout)); err != nil {
				b.demote()
			}
		}
		n, err := readChunkWithPolicyFunc(conn, b.data, forceBulk)
		if b.largeBytes > 0 {
			_ = conn.SetReadDeadline(time.Time{})
			if isMuxReadTimeout(err) {
				if n > 0 {
					return b.data[:n], nil
				}
				b.demote()
				continue
			}
		}
		if b.largeBytes == 0 && n == len(b.data) && err == nil {
			b.promoteAfterRead(n, err)
			if b.largeBytes > 0 {
				copy(b.data, b.small[:n])
				n, err = coalesceChunkWithPolicyFunc(conn, b.data, n, forceBulk)
			}
		}
		return b.data[:n], err
	}
}

func isMuxReadTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (b *muxSocketReadBuffer) promoteAfterRead(n int, err error) {
	if b.largeBytes > 0 || n != len(b.data) || err != nil || b.mux == nil {
		return
	}
	size := b.mux.readBufferSize()
	if size <= len(b.data) || !b.mux.reserveLargeReadBuffer(size) {
		return
	}
	b.data = make([]byte, size)
	b.largeBytes = size
}

func (b *muxSocketReadBuffer) demoteAfterSend(n int) {
	if n <= muxPriorityStreamBytes {
		b.demote()
	}
}

func (b *muxSocketReadBuffer) demote() {
	if b.largeBytes == 0 {
		return
	}
	b.data = b.small
	b.mux.releaseLargeReadBuffer(b.largeBytes)
	b.largeBytes = 0
}

func (b *muxSocketReadBuffer) close() {
	b.demote()
	b.data = nil
	b.small = nil
}

func (m *driveMux) reserveLargeReadBuffer(size int) bool {
	if m == nil || size <= muxSmallReadBuffer || size > muxLargeReadBudgetBytes {
		return false
	}
	m.largeReadMu.Lock()
	defer m.largeReadMu.Unlock()
	if m.largeReadBytes > muxLargeReadBudgetBytes-size {
		return false
	}
	m.largeReadBytes += size
	return true
}

func (m *driveMux) releaseLargeReadBuffer(size int) {
	if m == nil || size == 0 {
		return
	}
	m.largeReadMu.Lock()
	m.largeReadBytes -= size
	m.largeReadMu.Unlock()
}

func (m *driveMux) readBufferSize() int {
	if m == nil || m.t == nil {
		return muxSmallReadBuffer
	}
	if batch := m.normalBatchBytes(); batch > muxNormalFairBatch {
		payload := m.normalFramePayloadBytes()
		frames := (batch - muxBatchHeaderSize) / (payload + muxFrameHeaderSize)
		if frames < 1 {
			frames = 1
		}
		if frames > muxMaxFrames {
			frames = muxMaxFrames
		}
		size := frames * payload
		if size >= muxSmallReadBuffer {
			return size
		}
	}
	size := m.t.ChunkSize / 4
	if size < muxSmallReadBuffer {
		size = muxSmallReadBuffer
	}
	maxPayload := m.normalFramePayloadBytes()
	if maxPayload < muxSmallReadBuffer {
		maxPayload = muxSmallReadBuffer
	}
	if size > maxPayload {
		size = maxPayload
	}
	return size
}

func (m *driveMux) maxBatchBytes() int {
	size := m.t.ChunkSize
	if size < muxMinBatch {
		size = muxMinBatch
	}
	if size > muxMaxBatch {
		size = muxMaxBatch
	}
	return size
}

func (m *driveMux) normalBatchBytes() int {
	size := m.maxBatchBytes()
	if size > muxNormalBulkBatch {
		return muxNormalBulkBatch
	}
	return size
}

func (m *driveMux) normalFramePayloadBytes() int {
	size := m.normalBatchBytes() - muxBatchHeaderSize - muxFrameHeaderSize
	if fair := muxNormalFairBatch - muxBatchHeaderSize - muxFrameHeaderSize; size > fair {
		size = fair
	}
	if size < 1 {
		return 1
	}
	return size
}

func encodeMuxBatch(frames []muxFrame) ([]byte, error) {
	if len(frames) > 65535 {
		return nil, errors.New("too many mux frames")
	}
	const maxInt = int(^uint(0) >> 1)
	total := muxBatchHeaderSize
	for _, frame := range frames {
		if uint64(len(frame.Payload)) > uint64(^uint32(0)) || len(frame.Payload) > maxInt-muxFrameHeaderSize-total {
			return nil, errors.New("mux frame too large")
		}
		total += muxFrameHeaderSize + len(frame.Payload)
	}
	out := make([]byte, total)
	copy(out[0:4], muxMagic)
	out[4] = muxVersion
	binary.BigEndian.PutUint16(out[5:7], uint16(len(frames)))
	off := muxBatchHeaderSize
	for _, frame := range frames {
		out[off] = frame.Kind
		binary.BigEndian.PutUint64(out[off+1:off+9], frame.StreamID)
		binary.BigEndian.PutUint64(out[off+9:off+17], frame.Seq)
		binary.BigEndian.PutUint32(out[off+17:off+21], uint32(len(frame.Payload)))
		off += muxFrameHeaderSize
		copy(out[off:], frame.Payload)
		off += len(frame.Payload)
	}
	return out, nil
}

func decodeMuxBatch(data []byte) ([]muxFrame, error) {
	if len(data) < 7 || string(data[:4]) != muxMagic || data[4] != muxVersion {
		return nil, errors.New("bad mux batch header")
	}
	count := int(binary.BigEndian.Uint16(data[5:7]))
	// Every frame needs its fixed header before any payload. Reject impossible
	// counts before allocating from a peer-controlled uint16.
	if count > (len(data)-7)/muxFrameHeaderSize {
		return nil, errors.New("truncated mux frames")
	}
	frames := make([]muxFrame, 0, count)
	off := 7
	for i := 0; i < count; i++ {
		if muxFrameHeaderSize > len(data)-off {
			return nil, errors.New("truncated mux frame")
		}
		kind := data[off]
		streamID := binary.BigEndian.Uint64(data[off+1 : off+9])
		seq := binary.BigEndian.Uint64(data[off+9 : off+17])
		size := int(binary.BigEndian.Uint32(data[off+17 : off+21]))
		off += muxFrameHeaderSize
		if size < 0 || size > len(data)-off {
			return nil, errors.New("bad mux frame size")
		}
		var payload []byte
		if count == 1 {
			// Single-frame bulk batches can share the freshly decrypted buffer
			// without allocating a second multi-megabyte slice.
			payload = data[off : off+size : off+size]
		} else {
			payload = append([]byte(nil), data[off:off+size]...)
		}
		frames = append(frames, muxFrame{
			Kind:     kind,
			StreamID: streamID,
			Seq:      seq,
			Payload:  payload,
		})
		off += size
	}
	if off != len(data) {
		return nil, errors.New("trailing mux batch bytes")
	}
	return frames, nil
}

func encodedMuxFrameSize(frame muxFrame) int {
	return muxFrameHeaderSize + len(frame.Payload)
}

func encodeMuxOpenPayload(target string, initial []byte) []byte {
	targetBytes := []byte(target)
	var buf bytes.Buffer
	var hdr [2]byte
	if len(targetBytes) > 65535 {
		targetBytes = targetBytes[:65535]
	}
	binary.BigEndian.PutUint16(hdr[:], uint16(len(targetBytes)))
	buf.Write(hdr[:])
	buf.Write(targetBytes)
	buf.Write(initial)
	return buf.Bytes()
}

func decodeMuxOpenPayload(payload []byte) (string, []byte, error) {
	if len(payload) < 2 {
		return "", nil, errors.New("open payload too short")
	}
	targetLen := int(binary.BigEndian.Uint16(payload[:2]))
	if targetLen <= 0 || 2+targetLen > len(payload) {
		return "", nil, errors.New("bad open target length")
	}
	target := string(payload[2 : 2+targetLen])
	initial := append([]byte(nil), payload[2+targetLen:]...)
	return target, initial, nil
}

func muxDirPrefix(sid [16]byte, direction byte, clientID, runID string) string {
	return muxDirPrefixForTransport("muxv4", sid, direction, clientID, runID)
}

func muxDirPrefixForTransport(transport string, sid [16]byte, direction byte, clientID, runID string) string {
	base := fmt.Sprintf("%s/%s/%s/", normalizeMuxTransport(transport), SessionString(sid), directionName(direction))
	clientID = strings.TrimSpace(clientID)
	runID = strings.TrimSpace(runID)
	if clientID == "" {
		return base
	}
	if runID == "" {
		return fmt.Sprintf("%s%s/", base, clientID)
	}
	return fmt.Sprintf("%s%s/%s/", base, clientID, runID)
}

func muxObjectNameWithStreamIDs(sid [16]byte, direction byte, clientID, runID, epoch string, streamID uint64, streamIDs []uint64, lane int, seq uint64, frames int, frameMinSeq, frameMaxSeq uint64, bytes int, priority bool) string {
	return muxObjectNameWithStreamIDsForTransport("muxv4", sid, direction, clientID, runID, epoch, streamID, streamIDs, lane, seq, frames, frameMinSeq, frameMaxSeq, bytes, priority)
}

func muxObjectNameWithStreamIDsForTransport(transport string, sid [16]byte, direction byte, clientID, runID, epoch string, streamID uint64, streamIDs []uint64, lane int, seq uint64, frames int, frameMinSeq, frameMaxSeq uint64, bytes int, priority bool) string {
	epoch = strings.TrimSpace(epoch)
	if epoch == "" && normalizeMuxTransport(transport) == "muxv4" {
		epoch = "0000000000000000"
	}
	class := "p1"
	if priority {
		class = "p0"
	}
	streamPart := fmt.Sprintf("s%016x", streamID)
	if len(streamIDs) > 1 {
		parts := make([]string, 0, len(streamIDs))
		for _, id := range streamIDs {
			if id == 0 {
				continue
			}
			parts = append(parts, fmt.Sprintf("%016x", id))
		}
		if len(parts) > 1 {
			streamPart = "m" + strings.Join(parts, "-")
		}
	}
	base := fmt.Sprintf("%016x.f%d", seq, frames)
	if frameMinSeq > 0 && frameMaxSeq >= frameMinSeq {
		base += fmt.Sprintf(".r%016x-%016x", frameMinSeq, frameMaxSeq)
	}
	base += fmt.Sprintf(".b%d", bytes)
	return fmt.Sprintf("%s%s/%s/%s/l%02d/%s", muxDirPrefixForTransport(transport, sid, direction, clientID, runID), epoch, class, streamPart, lane, base)
}

func parseMuxObjectInfo(info ObjectInfo) (muxObjectMeta, bool) {
	name := info.Name
	parts := strings.Split(name, "/")
	if len(parts) < 9 || (parts[0] != "muxv4" && parts[0] != "muxv5") || !strings.HasPrefix(parts[len(parts)-2], "l") {
		return muxObjectMeta{}, false
	}
	classIdx := len(parts) - 3
	var streamID uint64
	var streamIDs []uint64
	if strings.HasPrefix(parts[classIdx], "s") {
		parsed, err := strconv.ParseUint(strings.TrimPrefix(parts[classIdx], "s"), 16, 64)
		if err != nil {
			return muxObjectMeta{}, false
		}
		streamID = parsed
		streamIDs = []uint64{parsed}
		classIdx--
	} else if strings.HasPrefix(parts[classIdx], "m") {
		for _, raw := range strings.Split(strings.TrimPrefix(parts[classIdx], "m"), "-") {
			parsed, err := strconv.ParseUint(raw, 16, 64)
			if err != nil || parsed == 0 {
				return muxObjectMeta{}, false
			}
			if len(streamIDs) == 0 {
				streamID = parsed
			}
			streamIDs = append(streamIDs, parsed)
		}
		if len(streamIDs) == 0 {
			return muxObjectMeta{}, false
		}
		classIdx--
	}
	if classIdx < 0 {
		return muxObjectMeta{}, false
	}
	class := parts[classIdx]
	if class != "p0" && class != "p1" {
		return muxObjectMeta{}, false
	}
	clientID := parts[3]
	runID := parts[4]
	epoch := parts[5]
	if clientID == "" || runID == "" {
		return muxObjectMeta{}, false
	}
	if parts[0] == "muxv5" {
		if clientID != strings.TrimSpace(clientID) || runID != strings.TrimSpace(runID) ||
			!isSafeObjectSegment(clientID) || !isSafeObjectSegment(runID) {
			return muxObjectMeta{}, false
		}
		if _, err := parseMuxGenerationV5(epoch); err != nil {
			return muxObjectMeta{}, false
		}
	}
	lane, err := strconv.Atoi(strings.TrimPrefix(parts[len(parts)-2], "l"))
	if err != nil {
		return muxObjectMeta{}, false
	}
	base := parts[len(parts)-1]
	dot := strings.IndexByte(base, '.')
	if dot <= 0 {
		return muxObjectMeta{}, false
	}
	seq, err := strconv.ParseUint(base[:dot], 16, 64)
	if err != nil {
		return muxObjectMeta{}, false
	}
	plainBytes := 0
	var frameMinSeq uint64
	var frameMaxSeq uint64
	frameRangeKnown := false
	metadataOnly := false
	for _, segment := range strings.Split(base[dot+1:], ".") {
		switch {
		case segment == "mo1":
			metadataOnly = true
		case strings.HasPrefix(segment, "b"):
			parsed, err := strconv.Atoi(strings.TrimPrefix(segment, "b"))
			if err == nil && parsed > 0 {
				plainBytes = parsed
			}
		case strings.HasPrefix(segment, "r"):
			bounds := strings.SplitN(strings.TrimPrefix(segment, "r"), "-", 2)
			if len(bounds) != 2 {
				continue
			}
			minSeq, minErr := strconv.ParseUint(bounds[0], 16, 64)
			maxSeq, maxErr := strconv.ParseUint(bounds[1], 16, 64)
			if minErr == nil && maxErr == nil && minSeq > 0 && maxSeq >= minSeq {
				frameMinSeq = minSeq
				frameMaxSeq = maxSeq
				frameRangeKnown = true
			}
		}
	}
	if plainBytes <= 0 && info.Size > 0 && info.Size <= int64(int(^uint(0)>>1)) {
		plainBytes = int(info.Size)
	}
	var updated time.Time
	if strings.TrimSpace(info.Updated) != "" {
		updated, _ = time.Parse(time.RFC3339Nano, info.Updated)
	}
	var inlineData []byte
	if len(info.InlineData) > 0 && len(info.InlineData) <= driveMetadataOnlyLargeMaxBytes {
		inlineData = bytes.Clone(info.InlineData)
	}
	if metadataOnly && class != "p0" {
		return muxObjectMeta{}, false
	}
	return muxObjectMeta{Name: name, ID: info.ID, InlineData: inlineData, MetadataOnly: metadataOnly, ClientID: clientID, RunID: runID, Epoch: epoch, Transport: parts[0], StreamID: streamID, StreamIDs: streamIDs, Lane: lane, Seq: seq, Priority: class == "p0", PlainBytes: plainBytes, FrameMinSeq: frameMinSeq, FrameMaxSeq: frameMaxSeq, FrameRangeKnown: frameRangeKnown, Updated: updated}, true
}

func muxShortName(name string) string {
	if len(name) <= 32 {
		return name
	}
	return name[len(name)-32:]
}

func randomStreamID() (uint64, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0, err
	}
	id := binary.BigEndian.Uint64(raw[:])
	if id == 0 {
		id = 1
	}
	return id, nil
}

func randomMuxEpoch() (string, error) {
	id, err := randomStreamID()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%016x", id), nil
}

func randomMuxEpochForTransport(transport string) (string, error) {
	if transport != "muxv5" {
		return randomMuxEpoch()
	}
	var generation [16]byte
	if _, err := rand.Read(generation[:]); err != nil {
		return "", err
	}
	if generation == [16]byte{} {
		return "", errors.New("mux v5 random generation was zero")
	}
	return hex.EncodeToString(generation[:]), nil
}
