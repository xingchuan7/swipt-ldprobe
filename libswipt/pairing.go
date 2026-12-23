//go:build !android

package libSwipt

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"

	"github.com/google/uuid"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	"github.com/swipt-automation/swipt/internal/coredevice/lockdown"
	"github.com/swipt-automation/swipt/internal/coredevice/pairing"
	"github.com/swipt-automation/swipt/internal/coredevice/vpnpeer"
)

type PairingHandler interface {
	OnPIN(pin string)
	OnPaired(record []byte)
	OnPairingFailed(message string)
}

type PairingResponder struct {
	handler   PairingHandler
	responder *pairing.Responder
	ctx       context.Context
	cancel    context.CancelFunc
}

func (d *Device) NewPairingResponder(hostName string, record []byte, handler PairingHandler) (*PairingResponder, error) {
	var identity *pairing.Record
	if len(record) > 0 {
		file, err := parsePairingFile(record)
		if err != nil {
			return nil, err
		}
		identity = file.remote
	}
	ctx, cancel := context.WithCancel(context.Background())
	responder, err := pairing.NewResponder(pairing.ResponderOptions{
		HostName: hostName,
		Identity: identity,
		OnPIN: func(pin string) {
			if ctx.Err() == nil {
				handler.OnPIN(pin)
			}
		},
		Logger: d.logFactory.NewLogger("pairing"),
	})
	if err != nil {
		cancel()
		return nil, err
	}
	return &PairingResponder{handler: handler, responder: responder, ctx: ctx, cancel: cancel}, nil
}

func (r *PairingResponder) Port() int32 { return int32(r.responder.Port()) }

func (r *PairingResponder) ServiceType() string { return pairing.ServiceType }

func (r *PairingResponder) ServiceName() string { return r.responder.ServiceName() }

func (r *PairingResponder) TXTRecord() TXTRecordEntryIterator {
	var entries []*TXTRecordEntry
	for key, value := range r.responder.TXTRecord() {
		entries = append(entries, &TXTRecordEntry{Key: key, Value: value})
	}
	return newIterator(entries)
}

func (r *PairingResponder) Start() {
	go r.accept()
}

func (r *PairingResponder) accept() {
	record, err := r.responder.Accept(r.ctx)
	var data []byte
	if err == nil {
		data, err = record.Marshal()
	}
	if r.ctx.Err() != nil {
		return
	}
	if err != nil {
		r.handler.OnPairingFailed(err.Error())
		return
	}
	r.handler.OnPaired(data)
}

func (r *PairingResponder) Close() {
	r.cancel()
	_ = r.responder.Close()
}

type pairingFile struct {
	remote   *pairing.Record
	lockdown *lockdown.PairRecord
}

func parsePairingFile(data []byte) (pairingFile, error) {
	record, err := lockdown.ParsePairRecord(data)
	if !errors.Is(err, lockdown.ErrNotPairRecord) {
		return pairingFile{lockdown: record}, err
	}
	remote, err := pairing.ParseRecord(data)
	return pairingFile{remote: remote}, err
}

type TXTRecordEntry struct {
	Key   string
	Value string
}

type TXTRecordEntryIterator interface {
	Len() int32
	HasNext() bool
	Next() *TXTRecordEntry
}

var _ TXTRecordEntryIterator = (*iterator[*TXTRecordEntry])(nil)

type PairingRecordInfo struct {
	DeviceName      string
	CanMatchService bool
	IsLockdown      bool
	UDID            string
}

func ParsePairingRecord(record []byte) (*PairingRecordInfo, error) {
	file, err := parsePairingFile(record)
	if err != nil {
		return nil, err
	}
	if file.lockdown != nil {
		return &PairingRecordInfo{
			IsLockdown: true,
			UDID:       file.lockdown.UDID,
		}, nil
	}
	return &PairingRecordInfo{
		DeviceName:      file.remote.DeviceName,
		CanMatchService: len(file.remote.AltIRK) == 16,
		UDID:            file.remote.DeviceUDID,
	}, nil
}

type LockdownPairingHandler interface {
	OnWaitingForTrust()
	OnPaired(record []byte)
	OnPairingFailed(message string)
}

type LockdownPairingSession struct {
	handler  LockdownPairingHandler
	hostName string
	logger   logger.ContextLogger
	ctx      context.Context
	cancel   context.CancelFunc
}

func (d *Device) NewLockdownPairingSession(hostName string, handler LockdownPairingHandler) *LockdownPairingSession {
	ctx, cancel := context.WithCancel(context.Background())
	if hostName == "" {
		hostName = "Swipt"
	}
	return &LockdownPairingSession{
		handler:  handler,
		hostName: hostName,
		logger:   d.logFactory.NewLogger("lockdown-pairing"),
		ctx:      ctx,
		cancel:   cancel,
	}
}

func (s *LockdownPairingSession) Start() {
	go s.run()
}

func (s *LockdownPairingSession) Close() {
	s.cancel()
}

func (s *LockdownPairingSession) run() {
	record, err := s.pair()
	if s.ctx.Err() != nil {
		return
	}
	if err != nil {
		s.handler.OnPairingFailed(err.Error())
		return
	}
	s.handler.OnPaired(record)
}

func (s *LockdownPairingSession) pair() ([]byte, error) {
	var dial lockdown.Dialer
	if peer, err := vpnpeer.Find(s.ctx, lockdown.Port, false); err == nil {
		s.logger.Info("lockdown pairing via VPN address: ", peer.Address)
		addr := peer.Address
		dial = func(ctx context.Context, port uint16) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", netip.AddrPortFrom(addr, port).String())
		}
	} else if s.ctx.Err() != nil {
		return nil, s.ctx.Err()
	} else {
		directAddr, directErr := lockdown.DirectAddress()
		if directErr != nil {
			return nil, E.Errors(err, directErr)
		}
		s.logger.Info("lockdown pairing via direct en0 address: ", directAddr)
		dial = lockdown.DirectDialer(directAddr)
	}

	value, err := lockdown.GetValue(s.ctx, dial, "UniqueDeviceID")
	if err != nil {
		return nil, E.Cause(err, "read device UDID from lockdownd")
	}
	udid, _ := value.(string)
	if udid == "" {
		return nil, E.New("lockdown: device returned an empty UniqueDeviceID")
	}

	systemBUID := strings.ToUpper(uuid.NewString())
	newPairing, err := lockdown.NewPairing(s.ctx, dial, systemBUID, udid, s.hostName)
	if err != nil {
		return nil, err
	}
	if s.ctx.Err() != nil {
		return nil, s.ctx.Err()
	}
	s.handler.OnWaitingForTrust()

	record, err := lockdown.Pair(s.ctx, dial, newPairing)
	if err != nil {
		return nil, err
	}
	if _, err := lockdown.ParsePairRecord(record); err != nil {
		return nil, E.Cause(err, "validate generated lockdown pair record")
	}
	return record, nil
}

func PairingRecordMatchesService(record []byte, identifier string, authTag string) bool {
	parsed, err := pairing.ParseRecord(record)
	return err == nil && parsed.MatchesService(identifier, authTag)
}
