package toast

import (
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/go-ole/go-ole"
	"golang.org/x/sys/windows/registry"
)

// keepFor is how many notifications can still be clicked. Windows forgets a click on one that was released.
const keepFor = 20

// Notifier shows notifications. Windows wants all calls from one thread, which the Notifier keeps for itself.
type Notifier struct {
	app   App
	jobs  chan job
	shown []*ole.IUnknown // only used by run
}

type job struct {
	do   func() error
	done chan error
}

// New registers app for the current user, and returns what shows its notifications. Those of an earlier run are removed from
// the notification centre: a click on them would do nothing.
func New(app App) (*Notifier, error) {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, registryPath(app), registry.SET_VALUE)
	if err != nil {
		return nil, fmt.Errorf("register the sender of notifications: %w", err)
	}
	defer key.Close()
	for name, value := range map[string]string{"DisplayName": app.Name, "IconUri": app.Icon} {
		if err := key.SetStringValue(name, value); err != nil {
			return nil, fmt.Errorf("register the sender of notifications: %w", err)
		}
	}
	n := &Notifier{app: app, jobs: make(chan job)}
	ready := make(chan error)
	go n.run(ready)
	return n, <-ready
}

func registryPath(app App) string { return `Software\Classes\AppUserModelId\` + app.ID }

// Show shows the notification. It returns ErrSwitchedOff when Windows would hide it.
func (n *Notifier) Show(t Toast) error {
	return n.do(func() error { return n.show(t) })
}

// Clear removes all notifications of the program from the notification centre. It waits for Windows no longer than limit.
func (n *Notifier) Clear(limit time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- n.do(n.clear) }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		return errors.New("Windows did not answer in time")
	}
}

func (n *Notifier) do(f func() error) error {
	done := make(chan error)
	n.jobs <- job{f, done}
	return <-done
}

func (n *Notifier) run(ready chan<- error) {
	runtime.LockOSThread() // for ever, like the notifier
	err := initialize()
	ready <- err
	if err != nil {
		return
	}
	if err := n.clear(); err != nil {
		log.Printf("Desktop: the notifications of the last run were not removed: %v", err)
	}
	for j := range n.jobs {
		j.done <- j.do()
	}
}

// initialize prepares the current thread for the Windows Runtime.
func initialize() error {
	const multithreaded, alreadyDone = 1, 1 // S_FALSE: something else in the program has used this thread before
	err := ole.RoInitialize(multithreaded)
	if e, ok := err.(*ole.OleError); ok && e.Code() == alreadyDone {
		return nil
	}
	return err
}

// The interfaces of Windows.UI.Notifications and Windows.Data.Xml.Dom, with the places of the used functions. The first six
// belong to every interface of the Windows Runtime.
var (
	iidManagerStatics   = ole.NewGUID("{50AC103F-D235-4598-BBEF-98FE4D1A3AD4}")
	iidManagerStatics2  = ole.NewGUID("{7AB93C52-0E48-4750-BA9D-1A4113981847}")
	iidToastFactory     = ole.NewGUID("{04124B20-82C6-4229-B109-FD9ED4662B53}")
	iidXMLDocument      = ole.NewGUID("{F7F3A506-1E87-42D6-BCFB-B8C809FA5494}")
	iidXMLDocumentIO    = ole.NewGUID("{6CD0E74E-EE65-4489-9EBF-CA43E87BA637}")
	iidActivatedHandler = ole.NewGUID("{AB54DE2D-97D9-5528-B6AD-105AFE156530}")
	iidActivatedArgs    = ole.NewGUID("{E3BF92F3-C197-436F-8265-0625824F8DAC}")
	iidAgile            = ole.NewGUID("{94EA2B94-E9CC-49E0-C0FF-EE64CA8F5B90}")
)

const (
	managerCreateNotifierWithID = 7
	managerGetHistory           = 6 // of iidManagerStatics2
	historyClearWithID          = 12
	factoryCreateToast          = 6
	documentIOLoad              = 6
	notifierShow                = 6
	notifierGetSetting          = 8
	toastAddActivated           = 11
	argsGetArguments            = 6
)

// call calls a function of a COM object by its place. Like the functions of package syscall, it keeps what args point to where
// it is during the call: Go moves the stack of a goroutine when it grows.
//
//go:uintptrescapes
func call(obj *ole.IUnknown, place int, args ...uintptr) error {
	table := *(**[32]uintptr)(unsafe.Pointer(obj))
	hr, _, _ := syscall.SyscallN(table[place], append([]uintptr{uintptr(unsafe.Pointer(obj))}, args...)...)
	if int32(hr) < 0 {
		return ole.NewError(hr)
	}
	return nil
}

// query returns another interface of the same object.
func query(obj *ole.IUnknown, iid *ole.GUID) (*ole.IUnknown, error) {
	var out *ole.IUnknown
	return out, call(obj, 0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
}

func factory(class string, iid *ole.GUID) (*ole.IUnknown, error) {
	f, err := ole.RoGetActivationFactory(class, iid)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", class, err)
	}
	return &f.IUnknown, nil
}

func (n *Notifier) show(t Toast) error {
	text, err := t.document()
	if err != nil {
		return err
	}
	document, err := loadDocument(text)
	if err != nil {
		return fmt.Errorf("the text of the notification: %w", err)
	}
	defer document.Release()

	manager, err := factory("Windows.UI.Notifications.ToastNotificationManager", iidManagerStatics)
	if err != nil {
		return err
	}
	defer manager.Release()
	id, err := ole.NewHString(n.app.ID)
	if err != nil {
		return err
	}
	defer ole.DeleteHString(id)
	var notifier *ole.IUnknown
	if err := call(manager, managerCreateNotifierWithID, uintptr(id), uintptr(unsafe.Pointer(&notifier))); err != nil {
		return fmt.Errorf("the sender of the notification: %w", err)
	}
	defer notifier.Release()
	var setting int32 // 0 is "enabled". An error means that Windows does not know the program yet.
	if err := call(notifier, notifierGetSetting, uintptr(unsafe.Pointer(&setting))); err == nil && setting != 0 {
		return ErrSwitchedOff
	}

	toasts, err := factory("Windows.UI.Notifications.ToastNotification", iidToastFactory)
	if err != nil {
		return err
	}
	defer toasts.Release()
	var toast *ole.IUnknown
	if err := call(toasts, factoryCreateToast, uintptr(unsafe.Pointer(document)), uintptr(unsafe.Pointer(&toast))); err != nil {
		return fmt.Errorf("the notification: %w", err)
	}
	if t.Clicked != nil {
		var token int64
		if err := call(toast, toastAddActivated, uintptr(unsafe.Pointer(newHandler(t.Clicked))), uintptr(unsafe.Pointer(&token))); err != nil {
			toast.Release()
			return fmt.Errorf("the click on the notification: %w", err)
		}
	}
	if err := call(notifier, notifierShow, uintptr(unsafe.Pointer(toast))); err != nil {
		toast.Release()
		return fmt.Errorf("show the notification: %w", err)
	}
	if n.shown = append(n.shown, toast); len(n.shown) > keepFor {
		n.shown[0].Release()
		n.shown = n.shown[1:]
	}
	return nil
}

func (n *Notifier) clear() error {
	manager, err := factory("Windows.UI.Notifications.ToastNotificationManager", iidManagerStatics2)
	if err != nil {
		return err
	}
	defer manager.Release()
	var history *ole.IUnknown
	if err := call(manager, managerGetHistory, uintptr(unsafe.Pointer(&history))); err != nil {
		return fmt.Errorf("the notification centre: %w", err)
	}
	defer history.Release()
	id, err := ole.NewHString(n.app.ID)
	if err != nil {
		return err
	}
	defer ole.DeleteHString(id)
	return call(history, historyClearWithID, uintptr(id))
}

func loadDocument(text string) (*ole.IUnknown, error) {
	object, err := ole.RoActivateInstance("Windows.Data.Xml.Dom.XmlDocument")
	if err != nil {
		return nil, err
	}
	defer object.Release()
	io, err := query(&object.IUnknown, iidXMLDocumentIO)
	if err != nil {
		return nil, err
	}
	defer io.Release()
	s, err := ole.NewHString(text)
	if err != nil {
		return nil, err
	}
	defer ole.DeleteHString(s)
	if err := call(io, documentIOLoad, uintptr(s)); err != nil {
		return nil, err
	}
	return query(&object.IUnknown, iidXMLDocument)
}

// handler is a COM object that Windows calls after a click: TypedEventHandler<ToastNotification, Object>.
type handler struct {
	table *handlerTable
	refs  int32

	clicked func(button bool)
}

type handlerTable struct{ queryInterface, addRef, release, invoke uintptr }

var (
	// handlers keeps the objects alive, and where they are, as long as Windows uses them.
	handlers   = map[*handler]*runtime.Pinner{}
	handlersMu sync.Mutex

	// The callbacks are made only once, because Go never frees them.
	table = sync.OnceValue(func() *handlerTable {
		return &handlerTable{
			queryInterface: syscall.NewCallback(handlerQuery),
			addRef:         syscall.NewCallback(func(h *handler) uintptr { return h.count(1) }),
			release:        syscall.NewCallback(func(h *handler) uintptr { return h.count(-1) }),
			invoke:         syscall.NewCallback(handlerInvoke),
		}
	})
)

// newHandler returns an object without an owner. Windows becomes its owner with add_Activated.
func newHandler(clicked func(button bool)) *handler {
	h := &handler{table: table(), clicked: clicked}
	pin := &runtime.Pinner{}
	pin.Pin(h)
	pin.Pin(h.table)
	handlersMu.Lock()
	handlers[h] = pin
	handlersMu.Unlock()
	return h
}

func (h *handler) count(change int32) uintptr {
	handlersMu.Lock()
	defer handlersMu.Unlock()
	h.refs += change
	if h.refs == 0 {
		if pin := handlers[h]; pin != nil {
			delete(handlers, h)
			pin.Unpin()
		}
	}
	return uintptr(h.refs)
}

func handlerQuery(h *handler, iid *ole.GUID, out **handler) uintptr {
	for _, known := range []*ole.GUID{ole.IID_IUnknown, iidActivatedHandler, iidAgile} {
		if ole.IsEqualGUID(iid, known) {
			h.count(1)
			*out = h
			return ole.S_OK
		}
	}
	*out = nil
	return ole.E_NOINTERFACE
}

func handlerInvoke(h *handler, _, args *ole.IUnknown) uintptr {
	button := false
	if args != nil {
		if a, err := query(args, iidActivatedArgs); err == nil {
			var s ole.HString
			if call(a, argsGetArguments, uintptr(unsafe.Pointer(&s))) == nil {
				button = s.String() == buttonArgument
				_ = ole.DeleteHString(s)
			}
			a.Release()
		}
	}
	go h.clicked(button) // Windows does not wait for it
	return ole.S_OK
}
