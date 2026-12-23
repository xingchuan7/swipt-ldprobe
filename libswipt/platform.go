//go:build !android

package libSwipt

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/swipt-automation/swipt/internal/api"
	"github.com/swipt-automation/swipt/internal/automation"
	"github.com/swipt-automation/swipt/internal/device"
	"github.com/swipt-automation/swipt/internal/graphics"
	"github.com/swipt-automation/swipt/internal/log"
)

const (
	SwipletAssetsFolder = automation.AssetsFolder
	SwipletDataFolder   = automation.DataFolder
	SwipletIconFile     = automation.IconFile
)

const (
	CallerApp       = string(automation.CallerApp)
	CallerShortcuts = string(automation.CallerShortcuts)
)

func IsJailbroken() bool {
	return device.LocalAvailable()
}

type PlatformOptions struct {
	SwipletDirectory      string
	SwipletCacheDirectory string
	Languages             StringIterator
	OSVersion             string
	AppBundleID           string
	AppVersion            string
	AppBuild              string
}

type PlatformHandler interface {
	OnDialog(dialogID int64, request string)
	OnDialogWithdrawn(dialogID int64)
	OnBackdrop(image []byte)
	OnServiceChanged(swiplet string, enabled bool, status string, message string, since int64)
	OnDatabaseChanged(swiplet string, database string, path string, table string, rowID int64)
	OnSwipletsChanged()
	OnAPIFailed(message string)
	OnShutdownRequested()
	OnRecordingFailed(message string)
	AppActive() bool
}

type Platform struct {
	logFactory *log.Factory
	handler    PlatformHandler
	appVersion string
	appBuild   string
	device     *Device
	host       *automation.Host
	dialog     automation.Dialog
	closed     chan struct{}

	dialogAccess sync.Mutex
	dialogs      map[int64]chan dialogAnswer
	lastDialog   int64

	apiAccess sync.Mutex
	api       *api.Server
}

func NewPlatform(options *PlatformOptions, handler PlatformHandler, deviceOptions *DeviceOptions, deviceHandler DeviceHandler) *Platform {
	p := &Platform{
		logFactory: newLogFactory(), handler: handler, appVersion: options.AppVersion, appBuild: options.AppBuild,
		closed: make(chan struct{}), dialogs: make(map[int64]chan dialogAnswer),
	}
	p.device = newDevice(deviceOptions, deviceHandler, p.logFactory)
	p.dialog = automation.Dialog{InApp: true, Backdrop: handler.OnBackdrop, Active: handler.AppActive, Ask: func(ctx context.Context, request string) (string, error) {
		return p.ask(ctx, request, handler.OnDialog, handler.OnDialogWithdrawn)
	}}
	languages := iteratorToArray[string](options.Languages)
	environment := func() automation.Environment {
		phone := p.device.connection.Phone().Environment()
		if runtime.GOOS == "ios" {
			phone.OSVersion = options.OSVersion
		}
		return automation.Environment{OSVersion: phone.OSVersion, Jailbroken: phone.Jailbroken, Languages: languages}
	}
	p.host = automation.New(automation.Options{
		Device:      automation.NewDevice(p.device.connection.Phone(), options.AppBundleID),
		Environment: environment,
		Directory:   options.SwipletDirectory,
		Caches:      options.SwipletCacheDirectory,
		LogFactory:  p.logFactory,
		Dialog:      p.dialog,
		Graphics: graphics.New(graphics.Options{
			Screen:            p.device.connection,
			Logger:            p.logFactory.NewLogger("graphics"),
			OnRecordingFailed: handler.OnRecordingFailed,
		}),
	})
	p.device.services = p.host
	return p
}

func (p *Platform) Device() *Device {
	return p.device
}

func (p *Platform) Start() error {
	if err := p.device.connection.Start(); err != nil {
		return err
	}
	go func() {
		err := p.host.WatchServices(context.Background(), func(swiplet string, state automation.ServiceState) {
			p.handler.OnServiceChanged(swiplet, state.Enabled, string(state.Status), state.Error, unixMilli(state.Since))
		})
		if err != nil {
			p.logFactory.Logger().Error("watch the services: ", err)
		}
	}()
	go p.host.WatchDatabases(context.Background(), "", func(change automation.DatabaseChange) {
		p.handler.OnDatabaseChanged(change.Swiplet, change.Database, change.Path, change.Table, change.RowID)
	})
	go func() {
		changed := p.host.SwipletsChanged()
		for {
			select {
			case <-changed:
				changed = p.host.SwipletsChanged()
				p.handler.OnSwipletsChanged()
			case <-p.closed:
				return
			}
		}
	}()
	p.host.Start()
	return nil
}

func (p *Platform) Close() error {
	close(p.closed)
	_ = p.SetAPI(nil)
	p.host.Close()
	return p.device.connection.Close()
}

func unixMilli(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixMilli()
}

type ActionCall struct {
	cancel context.CancelFunc
	run    func() (string, error)
}

type dialogAnswer struct {
	text      string
	dismissed bool
	failure   string
}

func (a dialogAnswer) result() (string, error) {
	switch {
	case a.failure != "":
		return "", E.New("show the dialog: ", a.failure)
	case a.dismissed:
		return "", automation.ErrDismissed
	}
	return a.text, nil
}

type ActionObserver interface {
	OnDialog(dialogID int64, request string)
	OnDialogWithdrawn(dialogID int64)
	OnValue(value string)
}

func (p *Platform) NewActionCall(swiplet, action, input, caller string, observer ActionObserver, showsInApp bool) *ActionCall {
	ctx, cancel := context.WithCancel(context.Background())
	dialog := automation.Dialog{InApp: showsInApp, Backdrop: p.handler.OnBackdrop, Active: p.handler.AppActive, Ask: func(ctx context.Context, request string) (string, error) {
		return p.ask(ctx, request, observer.OnDialog, observer.OnDialogWithdrawn)
	}}
	return &ActionCall{cancel: cancel, run: func() (string, error) {
		output, err := p.host.Call(ctx, automation.CallRequest{
			Swiplet: swiplet, Action: action, Input: json.RawMessage(input), Caller: automation.Caller(caller), Dialog: dialog,
			Emit: func(value json.RawMessage) { observer.OnValue(string(value)) },
		})
		return string(output), err
	}}
}

func (c *ActionCall) Run() (string, error) {
	defer c.cancel()
	output, err := c.run()
	if err != nil {
		// Failure.Error() is only the message; deliver the full Describe() stack to the
		// swiplet UI so error dialogs and copied text include where the failure happened.
		if failure, isFailure := automation.ScriptFailure(err); isFailure {
			return output, describedError{text: failure.Describe(), cause: err}
		}
	}
	return output, err
}

// describedError carries a full description while keeping the original error matchable.
type describedError struct {
	text  string
	cause error
}

func (e describedError) Error() string { return e.text }

func (e describedError) Unwrap() error { return e.cause }

func (c *ActionCall) Cancel() {
	c.cancel()
}

func (p *Platform) SetServiceEnabled(swiplet string, enabled bool) error {
	return p.host.SetServiceEnabled(swiplet, enabled)
}

func (p *Platform) LogSwiplet(swiplet string, level int32, message string) {
	p.host.Log(swiplet, log.Level(level), message)
}

func (p *Platform) ServiceState(swiplet string) *ServiceState {
	state, err := p.host.Service(swiplet)
	if err != nil {
		return &ServiceState{Status: string(automation.ServiceStopped)}
	}
	return &ServiceState{Enabled: state.Enabled, Status: string(state.Status), Error: state.Error, Since: unixMilli(state.Since)}
}

func (p *Platform) ask(ctx context.Context, request string, present func(dialogID int64, request string), withdraw func(dialogID int64)) (string, error) {
	answers := make(chan dialogAnswer, 1)
	p.dialogAccess.Lock()
	p.lastDialog++
	id := p.lastDialog
	p.dialogs[id] = answers
	p.dialogAccess.Unlock()
	present(id, request)
	select {
	case answer := <-answers:
		return answer.result()
	case <-ctx.Done():
		if p.takeDialog(id) != nil {
			withdraw(id)
		}
		return "", ctx.Err()
	}
}

func (p *Platform) takeDialog(id int64) chan dialogAnswer {
	p.dialogAccess.Lock()
	defer p.dialogAccess.Unlock()
	answers := p.dialogs[id]
	delete(p.dialogs, id)
	return answers
}

func (p *Platform) AnswerDialog(dialogID int64, answer string) {
	if answers := p.takeDialog(dialogID); answers != nil {
		answers <- dialogAnswer{text: answer}
	}
}

func (p *Platform) DismissDialog(dialogID int64) {
	if answers := p.takeDialog(dialogID); answers != nil {
		answers <- dialogAnswer{dismissed: true}
	}
}

func (p *Platform) FailDialog(dialogID int64, message string) {
	if answers := p.takeDialog(dialogID); answers != nil {
		answers <- dialogAnswer{failure: message}
	}
}

type abstractIterator[T any] interface {
	Next() T
	HasNext() bool
}

func iteratorToArray[T any](iterator abstractIterator[T]) []T {
	if iterator == nil {
		return nil
	}
	var values []T
	for iterator.HasNext() {
		values = append(values, iterator.Next())
	}
	return values
}
