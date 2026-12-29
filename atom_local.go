package atomos

import (
	"container/list"
	"context"
	"runtime/debug"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
)

// Actual Atom
// The implementations of a local Atom type.

type AtomLocal struct {
	retired    atomic.Bool
	writeFence uint64 // allocated per activation, independent of the shared shard fence
	// 对目前ElementLocal实例的引用。
	// 具体指向的ElementLocal对象对AtomLocal是只读的，因此对其所有的操作都需要加上读锁。
	// 指向ElementLocal引用只可以在Atom加载和Cosmos被更新时改变。
	//
	// Reference to current ElementLocal instance.
	// The concrete ElementLocal instance should be read-only, so read-lock is required when access to it.
	// The reference only be set when atomos load and main reload.
	element *ElementLocal

	// 基础Atomos，也是实现Atom无锁队列的关键。
	// Base atomos, the key of lockless queue of Atom.
	atomos *BaseAtomos

	// 引用计数，所以任何GetID操作之后都需要Release。
	// Reference count, thus we have to Release any ID after GetID.

	// Element的List容器的Element
	nameElement *list.Element

	// 当前实现
	elemImpl *ElementImplementation
}

// 生命周期相关
// Life Cycle

func newAtomLocal(name string, e *ElementLocal, current *ElementImplementation, lv LogLevel) (*AtomLocal, *Error) {
	id := &IDInfo{
		Type:    IDType_Atom,
		Cosmos:  e.atomos.id.Cosmos,
		Node:    e.atomos.id.Node,
		Element: e.atomos.id.Element,
		Atom:    name,
	}
	a := &AtomLocal{
		element:     e,
		atomos:      nil,
		nameElement: nil,
		elemImpl:    current,
	}
	instance, err := func() (at Atomos, err *Error) {
		defer func() {
			if r := recover(); r != nil {
				err = NewError(ErrCodeFrameworkRecoverFromPanic, "Atom: AtomConstructor panic.").AddStack(nil)
				a.element.cosmosLocal.Log().Error("AtomLocal: AtomConstructor panic. err=(%v)", r)
			}
		}()
		at = current.Developer.AtomConstructor(name)
		if at == nil {
			return nil, NewError(ErrCodeFrameworkIncorrectUsage, "Atom: AtomConstructor return nil.").AddStack(nil)
		}
		return at, nil
	}()
	if err != nil {
		return nil, err.AddStack(nil)
	}
	a.atomos = newBaseAtomos(a, id, lv, a, instance, e.cosmosLocal.process)
	// Stamp the per-instance epoch into the IDInfo so remote callers can detect
	// a stale handle after a halt+respawn (M5-0 instance_id check). Only the Atom
	// type carries a real instance_id; Element/Cosmos leave it 0.
	id.InstanceId = a.atomos.instanceID
	id.StartupId = e.cosmosLocal.process.startupID

	return a, nil
}

//
// Implementation of ID
//

func (a *AtomLocal) GetIDInfo() *IDInfo {
	return a.atomos.GetIDInfo()
}

func (a *AtomLocal) String() string {
	return a.atomos.String()
}

func (a *AtomLocal) Cosmos() CosmosNode {
	return a.element.cosmosLocal
}

func (a *AtomLocal) State() BaseAtomosState {
	return a.atomos.GetState()
}

func (a *AtomLocal) IdleTime() time.Duration {
	return a.atomos.idleTime()
}

// SyncMessagingByName
// 同步调用，通过名字调用Atom的消息处理函数。
func (a *AtomLocal) SyncMessagingByName(callerID ID, name string, in proto.Message, ext ...ArgsForBaseAtomos) (out proto.Message, err error) {
	return a.atomos.PushSyncMessage(callerID, name, in, ext...)
}

// AsyncMessagingByName
// 异步调用，通过名字调用Atom的消息处理函数。
func (a *AtomLocal) AsyncMessagingByName(callerID ID, name string, in proto.Message, callback func(proto.Message, error), ext ...ArgsForBaseAtomos) (errBeforeExec error) {
	return a.atomos.PushAsyncMessage(callerID, name, in, callback, ext...)
}

// asyncCallback
// 内部使用，仅供ID实现调用。
// Internal use only, for ID implementation only.
func (a *AtomLocal) asyncCallback(callerID ID, name string, startupID, asyncID uint64, reply proto.Message, err error) {
	a.atomos.PushAsyncMessageCallback(callerID, name, startupID, asyncID, reply, err)
}

func (a *AtomLocal) DecoderByName(name string) (MessageDecoder, MessageDecoder) {
	decoderFn, has := a.elemImpl.Interface.AtomDecoders[name]
	if !has {
		return nil, nil
	}
	return decoderFn.InDec, decoderFn.OutDec
}

// Kill
// 从另一个AtomLocal，或者从Main Script发送Kill消息给Atom。
// write Kill signal from other AtomLocal or from Main Script.
// 如果不实现ElementCustomizeAuthorization，则说明没有Kill的ID限制。
func (a *AtomLocal) Kill(callerID ID, ext ...ArgsForBaseAtomos) error {
	dev := a.element.elemImpl.Developer
	elemAuth, ok := dev.(ElementAuthorization)
	if ok && elemAuth != nil {
		if err := elemAuth.AtomCanKill(callerID); err != nil {
			return asError(err).AddStack(a)
		}
	}
	if manager := a.element.cosmosLocal.process.lifecycle; manager != nil {
		result, err := manager.halt(context.Background(), callerID, a.GetIDInfo(), lifecycleOperationArg(ext), "", false, ext...)
		if err != nil {
			return err
		}
		if result == nil {
			return NewError(ErrCodeOperationOutcomeUnknown, "lifecycle: empty halt result")
		}
		return errOrNil(result.Error)
	}

	return a.atomos.PushKillMail(callerID, ext...)
}

func (a *AtomLocal) SendWormhole(callerID ID, wormhole BaseAtomosWormhole, ext ...ArgsForBaseAtomos) error {
	return a.atomos.PushWormholeMailAndWaitReply(callerID, wormhole, ext...)
}

func (a *AtomLocal) getGoID() uint64 {
	return a.atomos.GetGoID()
}

// Implementation of AtomosUtilities

func (a *AtomLocal) Log() Logging {
	return a.atomos.Log()
}

func (a *AtomLocal) Task() Task {
	return a.atomos.Task()
}

// Implementation of SelfID
//
// SelfID，是Atom内部可以访问的Atom资源的概念。
// 通过AtomSelf，Atom内部可以访问到自己的Cosmos（CosmosSelf）、可以杀掉自己（KillSelf），以及提供Log和Task的相关功能。
//
// SelfID, a concept that provide Atom resource access to inner Atom.
// With SelfID, Atom can access its self-main with "CosmosSelf", can kill itself use "KillSelf" from inner.
// It also provides Log and Tasks method to inner Atom.

func (a *AtomLocal) CosmosMain() CosmosNode {
	return a.element.cosmosLocal
}

// KillSelf
// Atom kill itself from inner
func (a *AtomLocal) KillSelf() {
	if manager := a.element.cosmosLocal.process.lifecycle; manager != nil {
		// The lifecycle operation waits for the kill mail. Never block the
		// mailbox goroutine that must process it.
		go func() {
			result, err := manager.halt(context.Background(), a, a.GetIDInfo(), "", "", false)
			if err == nil {
				err = result.GetError()
			}
			if err != nil {
				a.Log().Error("Atom: KillSelf failed. err=(%v)", err)
			}
		}()
		return
	}
	if err := a.atomos.PushKillMail(a); err != nil {
		a.Log().Error("Atom: KillSelf failed. err=(%v)", asError(err).AddStack(a))
		return
	}
	a.Log().Info("Atom: KillSelf.")
}

func (a *AtomLocal) AsyncCallbackPending() int {
	return a.atomos.AsyncCallbackPending()
}

func (a *AtomLocal) Parallel(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				var err *Error
				defer func() {
					if r2 := recover(); r2 != nil {
						a.Log().Fatal("Atom: Parallel critical problem again. err=(%v)", err)
					}
				}()
				err = NewErrorf(ErrCodeFrameworkRecoverFromPanic, "Atom: Parallel recovers from panic.").AddPanicStack(a, 3, r)
				// Hook or Log
				if ar, ok := a.atomos.instance.(AtomosRecover); ok {
					ar.ParallelRecover(err)
				} else {
					a.Log().Fatal("Atom: Parallel critical problem. err=(%v)", err)
				}
				// Global hook
				a.element.cosmosLocal.process.onRecoverHook(a.atomos.id, err)
			}
		}()
		fn()
	}()
}

func (a *AtomLocal) Config() map[string][]byte {
	return a.element.cosmosLocal.runnable.config.Customize
}

func (a *AtomLocal) asyncSet(callback func(out proto.Message, err error)) (startupID, callbackID uint64) {
	return a.atomos.asyncSet(callback)
}

func (a *AtomLocal) asyncPop(asyncID uint64) func(out proto.Message, err error) {
	return a.atomos.asyncPop(asyncID)
}

// Implementation of AtomSelfID

func (a *AtomLocal) Persistence() AtomAutoData {
	p, ok := a.element.atomos.instance.(AutoData)
	if !ok || p == nil {
		return nil
	}
	return p.AtomAutoData()
}

// 邮箱控制器相关
// Mailbox Handler

func (a *AtomLocal) onSyncMessaging(fromID ID, name string, in proto.Message) (out proto.Message, err *Error) {
	handler := a.elemImpl.AtomHandlers[name]
	if handler == nil {
		return nil, NewErrorf(ErrCodeMessageHandlerNotFound,
			"Atom: Message handler not found. from=(%s),name=(%s),in=(%v)", fromID, name, in).AddStack(a)
	}
	return a.atomos.onSyncMessaging(fromID, name, handler, in)
}

func (a *AtomLocal) onAsyncMessaging(fromID ID, name string, startupID, asyncID uint64, in proto.Message) {
	handler := a.elemImpl.AtomHandlers[name]
	if handler == nil {
		if fromInternal, intErr := asIDInternal(fromID); intErr != nil {
			a.atomos.log.coreError("Atom: onAsyncMessaging caller ID invalid, error reply dropped. err=(%v)", intErr)
		} else {
			fromInternal.asyncCallback(a, name, startupID, asyncID, nil, NewErrorf(ErrCodeMessageHandlerNotFound, "Atom: onAsyncMessaging handler not found. from=(%s),name=(%s),in=(%v)", fromID, name, in).AddStack(a))
		}
		return
	}
	a.atomos.onAsyncMessaging(fromID, a, name, handler, startupID, asyncID, in)
}

func (a *AtomLocal) onAsyncMessagingCallback(asyncID uint64, in proto.Message, err error) {
	a.atomos.onAsyncMessagingCallback(asyncID, in, err)
}

func (a *AtomLocal) onFnCallback(callback *atomosCallback) {
	defer func() {
		if r := recover(); r != nil {
			defer func() {
				if r2 := recover(); r2 != nil {
					a.atomos.log.Fatal("AtomLocal: Recover from panic again when handling task. reason=(%v), stack=(%s)\n", r2, string(debug.Stack()))
				}
			}()
			if f := callback.recoverFn; f != nil {
				f(r)
			} else {
				a.atomos.log.Fatal("AtomLocal: Recover from panic when handling task. reason=(%v), stack=(%s)\n", r, string(debug.Stack()))
			}
		}
	}()
	callback.callback()
}

func (a *AtomLocal) onWormhole(from ID, wormhole BaseAtomosWormhole) *Error {
	holder, ok := a.atomos.instance.(AtomosAcceptWormhole)
	if !ok || holder == nil {
		return NewErrorf(ErrCodeOperationUnsupported, "Atom: Not supported wormhole. type=(%T)", a.atomos.instance).AddStack(a)
	}
	if err := holder.AcceptWormhole(from, wormhole); err != nil {
		return asError(err).AddStack(a)
	}
	return nil
}

// 有状态的Atom会在Halt被调用之后调用AtomSaver函数保存状态，期间Atom状态为Stopping。
// Stateful Atom will save data after Stopping method has been called, while is doing this, Atom is set to Stopping.

func (a *AtomLocal) onStopping(from ID, cancelled []uint64) (err *Error) {
	var save bool
	var data proto.Message
	defer func() {
		if r := recover(); r != nil {
			defer func() {
				if r2 := recover(); r2 != nil {
					a.Log().Fatal("Atom: Stopping recovers from panic. err=(%v)", err)
				}
			}()
			if err == nil {
				err = NewErrorf(ErrCodeFrameworkRecoverFromPanic, "Atom: Stopping recovers from panic.").AddPanicStack(a, 3, r, data)
			} else {
				err = err.AddPanicStack(a, 3, r, data)
			}
			// Hook or Log
			if ar, ok := a.atomos.instance.(AtomosRecover); ok {
				ar.StopRecover(err)
			} else {
				a.Log().Fatal("Atom: Stopping recovers from panic. err=(%v)", err)
			}
			// Global hook
			a.element.cosmosLocal.process.onRecoverHook(a.atomos.id, err)
		}
		a.element.elementAtomStopping(a)
	}()
	save, data = a.atomos.GetInstance().Halt(from, cancelled)
	if !save || a.retired.Load() {
		return nil
	}

	// Save data.
	impl := a.element.elemImpl
	if impl == nil {
		a.Log().Fatal("Atom: Stopping save data error. no element implement. id=(%s),element=(%+v),data=(%v)", a.atomos.GetIDInfo().Info(), a.element, data)
		return NewErrorf(ErrCodeAtomKillElementNoImplement, "Atom: Stopping save data error. no element implement. id=(%s),element=(%+v)",
			a.atomos.GetIDInfo().Info(), a.element).AddStack(a)
	}
	persistence, ok := impl.Developer.(AutoData)
	if !ok || persistence == nil {
		a.Log().Fatal("Atom: Stopping save data error. no auto data persistence. id=(%s),element=(%+v),data=(%v)", a.atomos.GetIDInfo().Info(), a.element, data)
		return NewErrorf(ErrCodeAtomKillElementNotImplementAutoDataPersistence, "Atom: Stopping save data error. no auto data persistence. id=(%s),element=(%+v)",
			a.atomos.GetIDInfo().Info(), a.element).AddStack(a)
	}
	atomPersistence := persistence.AtomAutoData()
	if atomPersistence == nil {
		a.Log().Fatal("Atom: Stopping save data error. no atom auto data persistence. id=(%s),element=(%+v),data=(%v)", a.atomos.GetIDInfo().Info(), a.element, data)
		return NewErrorf(ErrCodeAtomKillElementNotImplementAutoDataPersistence, "Atom: Stopping save data error. no atom auto data persistence. id=(%s),element=(%+v)",
			a.atomos.GetIDInfo().Info(), a.element).AddStack(a)
	}
	if fenced, ok := atomPersistence.(FencedAtomAutoData); ok && a.atomos.id.Incarnation != 0 && a.atomos.id.Fence != 0 {
		err = asError(fenced.SetAtomDataAtFence(a.atomos.id.Atom, data, a.atomos.id.Incarnation, max(a.writeFence, a.atomos.id.Fence)))
	} else {
		if a.atomos.process.lifecycle.managed() {
			return NewError(ErrCodeFencingRequired, "managed actors require fenced storage")
		}
		err = asError(atomPersistence.SetAtomData(a.atomos.id.Atom, data))
	}
	if err != nil {
		a.Log().Fatal("Atom: Stopping save data error. id=(%s),element=(%+v),data=(%v),err=(%v)", a.atomos.GetIDInfo().Info(), a.element, data, err)
		return err.AddStack(a, data)
	}
	return nil
}

// 内部实现
// INTERNAL

func (a *AtomLocal) elementAtomSpawn(current *ElementImplementation, persistence AutoData, arg proto.Message, args ...ArgsForBaseAtomos) (err *Error) {
	defer func() {
		if r := recover(); r != nil {
			defer func() {
				if r2 := recover(); r2 != nil {
					a.Log().Fatal("Atom: Spawn recovers from panic. err=(%v)", err)
				}
			}()
			if err == nil {
				err = NewErrorf(ErrCodeFrameworkRecoverFromPanic, "Atom: Spawn recovers from panic.").AddPanicStack(a, 3, r)
			} else {
				err = err.AddPanicStack(a, 3, r)
			}
			// Hook or Log
			if ar, ok := a.atomos.instance.(AtomosRecover); ok {
				ar.SpawnRecover(arg, err)
			} else {
				a.Log().Fatal("Atom: Spawn recovers from panic. err=(%v)", err)
			}
			// Global hook
			a.element.cosmosLocal.process.onRecoverHook(a.atomos.id, err)
		}
	}()

	// Get data and Spawning.
	var data proto.Message
	// 尝试进行自动数据持久化逻辑，如果支持的话，就会被执行。
	// 会从对象中GetAtomData，如果返回错误，证明服务不可用，那将会拒绝Atom的Spawn。
	// 如果GetAtomData拿不出数据，且Spawn没有传入参数，则认为是没有对第一次Spawn的Atom传入参数，属于错误。
	if persistence != nil {
		atomPersistence := persistence.AtomAutoData()
		if atomPersistence != nil {
			name := a.atomos.id.Atom
			var derr error
			data, derr = atomPersistence.GetAtomData(name)
			if err = asError(derr); err != nil {
				return err.AddStack(a)
			}
			if data == nil && arg == nil {
				return NewErrorf(ErrCodeAtomDataNotFound, "Atom data not found. name=(%s)", name).AddStack(a)
			}
		}
	}
	if err = asError(current.Interface.AtomSpawner(a, a.atomos.instance, arg, data, args...)); err != nil {
		return err.AddStack(a)
	}
	return nil
}
