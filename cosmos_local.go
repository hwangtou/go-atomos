package atomos

import (
	"runtime/debug"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
)

type CosmosLocal struct {
	process  *CosmosProcess
	runnable *CosmosRunnable

	atomos *BaseAtomos

	// Elements & Remote
	mutex    sync.RWMutex
	elements map[string]*ElementLocal
}

// Implementation of ID

func (c *CosmosLocal) GetIDInfo() *IDInfo {
	if c == nil {
		return nil
	}
	return c.atomos.GetIDInfo()
}

func (c *CosmosLocal) String() string {
	return c.atomos.String()
}

func (c *CosmosLocal) Cosmos() CosmosNode {
	return c
}

func (c *CosmosLocal) State() BaseAtomosState {
	return c.atomos.GetState()
}

func (c *CosmosLocal) IdleTime() time.Duration {
	return c.atomos.idleTime()
}

func (c *CosmosLocal) SyncMessagingByName(callerID ID, name string, in proto.Message, ext ...ArgsForBaseAtomos) (out proto.Message, err error) {
	return c.atomos.PushSyncMessage(callerID, name, in, ext...)
}

func (c *CosmosLocal) AsyncMessagingByName(callerID ID, name string, in proto.Message, callback func(out proto.Message, err error), ext ...ArgsForBaseAtomos) (errBeforeExec error) {
	return c.atomos.PushAsyncMessage(callerID, name, in, callback, ext...)
}

func (c *CosmosLocal) asyncCallback(callerID ID, name string, startupID, asyncID uint64, reply proto.Message, err error) {
	c.atomos.PushAsyncMessageCallback(callerID, name, startupID, asyncID, reply, err)
}

func (c *CosmosLocal) DecoderByName(name string) (MessageDecoder, MessageDecoder) {
	return nil, nil
}

func (c *CosmosLocal) Kill(callerID ID, ext ...ArgsForBaseAtomos) error {
	return NewError(ErrCodeOperationUnsupported, "Cosmos: Cannot kill local.").AddStack(c)
}

func (c *CosmosLocal) SendWormhole(callerID ID, wormhole BaseAtomosWormhole, ext ...ArgsForBaseAtomos) error {
	return NewError(ErrCodeOperationUnsupported, "Cosmos: Cannot send wormhole to local.").AddStack(c)
}

func (c *CosmosLocal) getGoID() uint64 {
	return c.atomos.GetGoID()
}

// Implementation of AtomosUtilities

func (c *CosmosLocal) Log() Logging {
	return c.atomos.Log()
}

// coreLog returns the internal logging extension of the local cosmos logger.
// Framework loggers are always *atomosLogging, so no assertion is needed.
func (c *CosmosLocal) coreLog() loggingInternal {
	return &c.atomos.log
}

func (c *CosmosLocal) Task() Task {
	return c.atomos.Task()
}

// Implementation of atomos.SelfID
//
// SelfID，是Atom内部可以访问的Atom资源的概念。
// 通过AtomSelf，Atom内部可以访问到自己的Cosmos（CosmosSelf）、可以杀掉自己（KillSelf），以及提供Log和Task的相关功能。
//
// SelfID, a concept that provide Atom resource access to inner Atom.
// With SelfID, Atom can access its self-main with "CosmosSelf", can kill itself use "KillSelf" from inner.
// It also provides Log and Tasks method to inner Atom.

func (c *CosmosLocal) CosmosMain() CosmosNode {
	return c
}

// KillSelf
// Atom kill itself from inner
func (c *CosmosLocal) KillSelf() {
	c.Log().Info("Cosmos: Cannot KillSelf.")
}

func (c *CosmosLocal) AsyncCallbackPending() int {
	return 0
}

func (c *CosmosLocal) Parallel(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				var err *Error
				defer func() {
					if r2 := recover(); r2 != nil {
						c.Log().Fatal("Cosmos: Parallel critical problem again. err=(%v)", err)
					}
				}()
				err = NewErrorf(ErrCodeFrameworkRecoverFromPanic, "Cosmos: Parallel recovers from panic.").AddPanicStack(c, 3, r)
				// Hook or Log
				if ar, ok := c.atomos.instance.(AtomosRecover); ok {
					ar.ParallelRecover(err)
				} else {
					c.Log().Fatal("Cosmos: Parallel critical problem. err=(%v)", err)
				}
				// Global hook
				c.process.onRecoverHook(c.atomos.id, err)
			}
		}()
		fn()
	}()
}

func (c *CosmosLocal) Config() map[string][]byte {
	return c.runnable.config.Customize
}

func (c *CosmosLocal) asyncSet(callback func(out proto.Message, err error)) (startupID, callbackID uint64) {
	return c.atomos.asyncSet(callback)
}

func (c *CosmosLocal) asyncPop(asyncID uint64) func(out proto.Message, err error) {
	return c.atomos.asyncPop(asyncID)
}

// Implementation of CosmosNode

func (c *CosmosLocal) GetNodeName() string {
	// The node name is immutable. Ownership checks read it on both
	// admission and dispatch, without exporting the underlying IDInfo.
	return c.atomos.id.Node
}

func (c *CosmosLocal) CosmosIsLocal() bool {
	return true
}

func (c *CosmosLocal) CosmosGetElementID(elemName string, args ...ArgsForBaseAtomos) (ID, error) {
	e, err := c.getGlobalElement(elemName, "")
	if err != nil {
		return nil, err.AddStack(c)
	}
	return e, nil
}

func (c *CosmosLocal) CosmosGetAtomID(elemName, name string, args ...ArgsForBaseAtomos) (id ID, tracker *IDTracker, err error) {
	if c.process.lifecycle != nil {
		return c.strictGet(elemName, name, args...)
	}
	e, ierr := c.getGlobalElement(elemName, name)
	if ierr != nil {
		return nil, nil, ierr.AddStack(c)
	}
	localArgs := make([]ArgsForBaseAtomos, 0, len(args)+1)
	localArgs = append(localArgs, args...)
	localArgs = append(localArgs, ArgBaseAtomosFromLocalOnly())
	id, tracker, gerr := e.GetAtomID(name, c.newLocalIDTrackerInfo(), localArgs...)
	if gerr != nil {
		return nil, nil, asError(gerr).AddStack(c)
	}
	return id, tracker, nil
}

func (c *CosmosLocal) CosmosSpawnAtom(callerID SelfID, elemName, name string, arg proto.Message, args ...ArgsForBaseAtomos) (ID, *IDTracker, error) {
	e, err := c.getGlobalElement(elemName, name)
	if err != nil {
		return nil, nil, err.AddStack(c)
	}
	if c.process.lifecycle != nil {
		return c.strictSpawn(callerID, e, elemName, name, arg, args...)
	}
	localArgs := make([]ArgsForBaseAtomos, 0, len(args)+1)
	localArgs = append(localArgs, args...)
	localArgs = append(localArgs, ArgBaseAtomosFromLocalOnly())
	return e.SpawnAtom(callerID, name, arg, c.newLocalIDTrackerInfo(), localArgs...)
}

// newLocalIDTrackerInfo returns a non-nil IDTrackerInfo for a local spawn/get,
// satisfying the non-nil contract enforced by ElementLocal.GetAtomID/SpawnAtom
// (fromLocalOrRemote requires a tracker so addRefAtom can record the reference).
//
// The caller's file:line (via runtime.Caller) is captured only when debug
// diagnostics are enabled; in production a zero-value IDTrackerInfo is returned,
// avoiding the runtime.Caller + runtime.FuncForPC + string allocation cost on
// the hot path. addRef (atomos_id_tracker.go) treats a zero-value info the same
// as a nil one for diagnostic purposes, so no debug data is lost either way.
func (c *CosmosLocal) newLocalIDTrackerInfo() *IDTrackerInfo {
	if c.process.idTrackerDebug {
		return NewIDTrackerInfoFromLocalGoroutine(3)
	}
	return &IDTrackerInfo{}
}

func (c *CosmosLocal) ElementBroadcast(callerID ID, key, contentType string, contentBuffer []byte) (err error) {
	elems, ierr := c.getLocalAllElements()
	if ierr != nil {
		return ierr.AddStack(c)
	}
	var firstErr error
	for _, elem := range elems {
		if elem.elemImpl == nil {
			continue
		}
		if _, has := elem.elemImpl.ElementHandlers[ElementBroadcastName]; !has {
			continue
		}
		if err := elem.AsyncMessagingByName(c, ElementBroadcastName, &ElementBroadcastI{
			Key:           key,
			ContentType:   contentType,
			ContentBuffer: contentBuffer,
		}, func(message proto.Message, err error) {
			if err != nil {
				c.Log().Error("Cosmos: ElementBroadcast error. err=(%v)", err)
			}
		}); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			c.Log().Error("Cosmos: ElementBroadcast error. err=(%v)", err)
		}
	}
	return firstErr
}

// Main as an Atomos

func (c *CosmosLocal) Halt(from ID, cancelled []uint64) (save bool, data proto.Message) {
	c.Log().Fatal("Cosmos: Stopping of CosmosLocal should not be called.")
	return false, nil
}

// 邮箱控制器相关
// Mailbox Handler

func (c *CosmosLocal) onSyncMessaging(fromID ID, name string, in proto.Message) (out proto.Message, err *Error) {
	return nil, NewError(ErrCodeMainCannotMessage, "Cosmos: Cannot send cosmos message.").AddStack(c)
}

func (c *CosmosLocal) onAsyncMessaging(fromID ID, name string, startupID, asyncID uint64, in proto.Message) {
	fromInternal, err := asIDInternal(fromID)
	if err != nil {
		c.atomos.log.coreError("Cosmos: onAsyncMessaging caller ID invalid, error reply dropped. err=(%v)", err)
		return
	}
	fromInternal.asyncCallback(c, name, startupID, asyncID, nil, NewError(ErrCodeMainCannotMessage, "Cosmos: Cannot send cosmos async message.").AddStack(c))
}

func (c *CosmosLocal) onAsyncMessagingCallback(asyncID uint64, in proto.Message, err error) {
	c.atomos.onAsyncMessagingCallback(asyncID, in, err)
}

func (c *CosmosLocal) onFnCallback(callback *atomosCallback) {
	defer func() {
		if r := recover(); r != nil {
			defer func() {
				if r2 := recover(); r2 != nil {
					c.atomos.log.Fatal("CosmosLocal: Recover from panic again when handling task. reason=(%v), stack=(%s)\n", r2, string(debug.Stack()))
				}
			}()
			if f := callback.recoverFn; f != nil {
				f(r)
			} else {
				c.atomos.log.Fatal("CosmosLocal: Recover from panic when handling task. reason=(%v), stack=(%s)\n", r, string(debug.Stack()))
			}
		}
	}()
	callback.callback()
}

func (c *CosmosLocal) onWormhole(from ID, wormhole BaseAtomosWormhole) *Error {
	holder, ok := c.atomos.instance.(AtomosAcceptWormhole)
	if !ok || holder == nil {
		err := NewErrorf(ErrCodeOperationUnsupported, "Cosmos: Not supported wormhole. type=(%T)", c.atomos.instance)
		c.Log().Error("%s", err.Message)
		return err
	}
	if err := holder.AcceptWormhole(from, wormhole); err != nil {
		return asError(err).AddStack(c)
	}
	return nil
}

func (c *CosmosLocal) onStopping(from ID, cancelled []uint64) (err *Error) {
	c.Log().Info("Cosmos: Now exiting.")

	// Close every element before stopping any one of them, so a late spawn on a
	// later element cannot publish after that element's final snapshot.
	c.mutex.RLock()
	elements := make([]*ElementLocal, 0, len(c.elements))
	for _, elem := range c.elements {
		elements = append(elements, elem)
	}
	c.mutex.RUnlock()
	for _, elem := range elements {
		elem.closeAtomSpawnAdmission()
	}

	// runnable is nil in bare test fixtures (and cannot contain elements then);
	// guard instead of panicking on the nil dereference.
	if c.runnable == nil {
		return nil
	}

	// Unload local elements and its atomos.
	for i := len(c.runnable.spawnOrder) - 1; i >= 0; i -= 1 {
		name := c.runnable.spawnOrder[i]
		elem, has := c.elements[name]
		if !has {
			continue
		}
		ext := []ArgsForBaseAtomos{&argBaseAtomosWaitKilled{}}
		if perr := elem.atomos.PushKillMail(c, ext...); perr != nil {
			c.Log().Error("Cosmos: Exiting kill element error. element=(%s),err=(%v)", name, perr)
		}
	}

	//c.elements = nil
	//c.runnable = nil
	//c.process = nil

	return nil
}

// 内部实现
// INTERNAL

func (c *CosmosLocal) getClusterElementsInfo() map[string]*IDInfo {
	c.mutex.RLock()
	m := make(map[string]*IDInfo, len(c.elements))
	for name, elem := range c.elements {
		m[name] = elem.GetIDInfo()
	}
	c.mutex.RUnlock()
	return m
}

func (c *CosmosLocal) getGlobalElement(elemName, atomName string) (Element, *Error) {
	if !c.process.cluster.enable {
		return c.getLocalElement(elemName)
	}
	router := c.runnable.mainRouter
	managed := atomName != "" && c.process.lifecycle.managed()
	if router == nil && !managed {
		e, err := c.getLocalElement(elemName)
		if err != nil {
			return nil, err.AddStack(c)
		}
		return e, nil
	}

	var nodeName string
	has := true
	if router != nil {
		nodeName, has = router.GetCosmosNodeName(c.GetNodeName(), elemName, atomName)
	}
	if !has {
		return nil, NewErrorf(ErrCodeElementNotFound, "Cosmos: GetCosmossNodeName failed. element=(%s),atomName=(%s)", elemName, atomName).AddStack(c)
	}

	if managed {
		ctx, cancel := etcdContext()
		defer cancel()
		var failure *Error
		nodeName, failure = c.process.lifecycle.place(ctx, elemName, atomName, nodeName)
		if failure != nil {
			return nil, failure
		}
	}
	if nodeName == c.GetNodeName() {
		e, err := c.getLocalElement(elemName)
		if err != nil {
			return nil, err.AddStack(c)
		}
		return e, nil
	} else {
		c.process.cluster.remoteMutex.RLock()
		defer c.process.cluster.remoteMutex.RUnlock()
		cr, has := c.process.cluster.remoteCosmos[nodeName]
		if !has {
			return nil, NewErrorf(ErrCodeElementNotFound, "Cosmos: Remote element not found. name=(%s)", elemName).AddStack(c)
		}
		e, err := cr.getElement(elemName)
		if err != nil {
			return nil, err.AddStack(c)
		}
		return e, nil
	}
}

func (c *CosmosLocal) getLocalElement(name string) (elem *ElementLocal, err *Error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	if c.runnable == nil {
		return nil, NewError(ErrCodeMainRunnableNotFound, "Cosmos: It's not running.").AddStack(c)
	}
	elem, has := c.elements[name]
	if !has {
		return nil, NewErrorf(ErrCodeElementNotFound, "Cosmos: Local element not found. name=(%s)", name).AddStack(c)
	}
	return elem, nil
}

func (c *CosmosLocal) getLocalAllElements() (elems []*ElementLocal, err *Error) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	if c.runnable == nil {
		return nil, NewError(ErrCodeMainRunnableNotFound, "Cosmos: It's not running.").AddStack(c)
	}
	for _, elem := range c.elements {
		elems = append(elems, elem)
	}
	return elems, nil
}

func (c *CosmosLocal) trySpawningElements() (err *Error) {
	// Spawn
	// TODO 有个问题，如果这里的Spawn逻辑需要用到新的helper里面的配置，那就会有问题，所以Spawn尽量不要做对其它Cosmos的操作，延后到Script。
	var loaded []*ElementLocal
	for _, name := range c.runnable.spawnOrder {
		impl := c.runnable.implements[name]
		if impl == nil {
			err = NewErrorf(ErrCodeElementNotFound, "Cosmos: Element not found. name=(%s)", name).AddStack(c)
			c.Log().Fatal("Cosmos: Spawning element failed. name=(%s),err=(%s)", name, err.Message)
			break
		}
		elem, e := c.cosmosElementSpawn(c.runnable, impl)
		if e != nil {
			err = e.AddStack(c)
			c.Log().Fatal("Cosmos: Spawning element failed. name=(%s),err=(%s)", impl.Interface.Config.Name, err.Message)
			break
		}
		loaded = append(loaded, elem)
	}
	if err != nil {
		for _, elem := range loaded {
			ext := []ArgsForBaseAtomos{&argBaseAtomosWaitKilled{}}
			if e := elem.atomos.PushKillMail(c, ext...); e != nil {
				c.Log().Fatal("Cosmos: Spawning element failed, kill failed. name=(%s),err=(%v)", elem.atomos.id.Element, asError(e).AddStack(c))
			}
		}
		c.Log().Fatal("Cosmos: Spawning element has rollback.")
		return
	}
	for _, elem := range loaded {
		s, ok := elem.atomos.instance.(ElementStartRunning)
		if !ok || s == nil {
			continue
		}
		go func(s ElementStartRunning, elemID *IDInfo) {
			defer func() {
				if r := recover(); r != nil {
					var err *Error
					defer func() {
						if r2 := recover(); r2 != nil {
							c.Log().Fatal("Cosmos: StartRunning recovers from panic. err=(%v)", err)
						}
					}()
					err = NewErrorf(ErrCodeMainStartRunningPanic, "Cosmos: StartRunning recovers from panic.").AddPanicStack(c, 3, r)
					// Hook or Log
					if ar, ok := c.atomos.instance.(AtomosRecover); ok {
						ar.ParallelRecover(err)
					} else {
						c.Log().Fatal("Cosmos: StartRunning recovers from panic. err=(%v)", err)
					}
					// Global hook
					c.process.onRecoverHook(elemID, err)
				}
			}()
			s.StartRunning()
		}(s, elem.atomos.id)
	}
	return nil
}

func (c *CosmosLocal) cosmosElementSpawn(r *CosmosRunnable, i *ElementImplementation) (elem *ElementLocal, err *Error) {
	defer func() {
		if r := recover(); r != nil {
			defer func() {
				if r2 := recover(); r2 != nil {
					c.Log().Fatal("Element: Spawn recovers from panic. err=(%v)", err)
				}
			}()
			if err == nil {
				err = NewErrorf(ErrCodeFrameworkRecoverFromPanic, "Element: Spawn Element recovers from panic.").AddPanicStack(c, 4, r)
			} else {
				err = err.AddPanicStack(c, 4, r)
			}
			// Hook or Log
			if ar, ok := c.atomos.instance.(AtomosRecover); ok {
				ar.SpawnRecover(nil, err)
			} else {
				c.Log().Fatal("Element: Spawn recovers from panic. err=(%v)", err)
			}
			// Global hook
			c.process.onRecoverHook(c.process.local.atomos.id, err)
		}
	}()
	name := i.Interface.Config.Name

	elem = newElementLocal(c, r, i)

	c.mutex.Lock()
	_, has := c.elements[name]
	if !has {
		c.elements[name] = elem
	}
	c.mutex.Unlock()
	if has {
		return nil, NewErrorf(ErrCodeElementLoaded, "Cosmos: Spawn Element exists. name=(%s)", name).AddStack(c)
	}

	// Element的Spawn逻辑。
	if err = elem.atomos.start(func() *Error {
		if err := elem.cosmosElementSpawn(c, r, i); err != nil {
			return err.AddStack(elem)
		}
		return nil
	}); err != nil {
		c.mutex.Lock()
		delete(c.elements, name)
		c.mutex.Unlock()
		return nil, err.AddStack(elem)
	}
	return elem, nil
}

func (c *CosmosLocal) GetCosmosNode(name string) *CosmosRemote {
	c.process.cluster.remoteMutex.RLock()
	defer c.process.cluster.remoteMutex.RUnlock()
	return c.process.cluster.remoteCosmos[name]
}
