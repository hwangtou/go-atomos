package atomos

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

// Atom

// NewOperationID returns a random 128-bit operation ID encoded as 32 lowercase
// hexadecimal characters. Reuse the same ID when retrying one controlled
// lifecycle operation.
func NewOperationID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// Base Atomos

// ArgBaseAtomosTimeout creates an argument that specifies a timeout duration for BaseAtomos operations.
// 创建一个参数，指定BaseAtomos操作的超时时间。
// Example usage:
// toID.SyncMessagingByName(callerID, "message_name", inMessage, atomos.ArgBaseAtomosTimeout(5*time.Second))
func ArgBaseAtomosTimeout(timeout time.Duration) ArgsForBaseAtomos {
	return argBaseAtomosTimeout{timeout: timeout}
}

// ArgBaseAtomosAppendToHead creates an argument that indicates the message should be appended to the head of the mailbox queue.
// 创建一个参数，表示消息应添加到邮箱队列的头部。
// Example usage:
// toID.AsyncMessagingByName(callerID, "message_name", inMessage, callback, atomos.ArgBaseAtomosAppendToHead())
func ArgBaseAtomosAppendToHead() ArgsForBaseAtomos {
	return argBaseAtomosAppendToHead{}
}

// ArgBaseAtomosWaitKilled creates an argument that indicates the operation should wait until the BaseAtomos is killed.
// 创建一个参数，表示操作应等待直到BaseAtomos被终止。
// Example usage:
// toID.Kill(callerID, atomos.ArgBaseAtomosWaitKilled())
func ArgBaseAtomosWaitKilled() ArgsForBaseAtomos {
	return argBaseAtomosWaitKilled{}
}

// ArgBaseAtomosAny attaches arbitrary data to spawn/load operations. The
// receiving ElementLoader or spawner can recover it with ArgBaseAtomosAnyValue.
// It is not a sync/async message argument.
// 创建用于 Spawn/Load 上下文的任意数据参数，不用于普通 sync/async 消息。
// Example usage:
// cosmos.CosmosSpawnAtom(callerID, "Element", "atom", spawnArg, atomos.ArgBaseAtomosAny(myData))
func ArgBaseAtomosAny(v any) ArgsForBaseAtomos {
	return argBaseAtomosWithAny{Any: v}
}

// ArgBaseAtomosAnyValue extracts the payload previously wrapped by
// ArgBaseAtomosAny. It reports false if arg was not created by
// ArgBaseAtomosAny (including nil).
// 提取先前由 ArgBaseAtomosAny 包装的任意数据。若 arg 不是由
// ArgBaseAtomosAny 创建（含 nil），返回 false。
// Example usage (e.g. in ElementLoader.Load, to recognize a test context
// passed through Spawn args):
//
//	for _, arg := range args {
//		if v, ok := atomos.ArgBaseAtomosAnyValue(arg); ok {
//			if t, isTest := v.(*testing.T); isTest { ... }
//		}
//	}
func ArgBaseAtomosAnyValue(arg ArgsForBaseAtomos) (any, bool) {
	switch a := arg.(type) {
	case argBaseAtomosWithAny:
		return a.Any, true
	case *argBaseAtomosWithAny:
		if a != nil {
			return a.Any, true
		}
	}
	return nil, false
}

// ArgBaseAtomosFromLocalOnly marks an Element.GetAtomID/SpawnAtom call as
// user-originated from a local caller: the framework tracks an IDTracker
// reference for the returned ID (tracker must be non-nil).
// 创建一个参数，标记 Element.GetAtomID/SpawnAtom 调用来自本地用户调用：
// 框架为返回的 ID 跟踪 IDTracker 引用（tracker 必须非 nil）。
// Example usage:
// elem.GetAtomID(name, tracker, atomos.ArgBaseAtomosFromLocalOnly())
func ArgBaseAtomosFromLocalOnly() ArgsForBaseAtomos {
	return argBaseAtomosFromLocalOnly{}
}

// ArgBaseAtomosFromRemoteOnly marks an Element.GetAtomID/SpawnAtom call as
// user-originated from a remote caller. It is equivalent to
// ArgBaseAtomosFromLocalOnly in the local Element implementation and is
// ignored by remote Element implementations; when neither mark is given the
// call is treated as framework-internal (no tracker tracking), which keeps
// the previous fromLocalOrRemote=false behavior.
// 创建一个参数，标记 Element.GetAtomID/SpawnAtom 调用来自远程用户调用。
// 在本地 Element 实现中与 ArgBaseAtomosFromLocalOnly 等价；远程 Element 实现忽略之；
// 缺省（两者都不给）按框架内部调用处理（不跟踪 tracker），保持原 fromLocalOrRemote=false 的行为。
// Example usage:
// elem.SpawnAtom(callerID, name, arg, tracker, atomos.ArgBaseAtomosFromRemoteOnly())
func ArgBaseAtomosFromRemoteOnly() ArgsForBaseAtomos {
	return argBaseAtomosFromRemoteOnly{}
}

// ArgBaseAtomosOperationID associates a stable operation ID with a lifecycle
// operation. Controlled RPCs carry it separately from CosmosArgs.
func ArgBaseAtomosOperationID(operationID string) ArgsForBaseAtomos {
	return argBaseAtomosOperationID{operationID: operationID}
}

// ArgBaseAtomosRetryable marks a remote asynchronous message as safe for
// at-least-once retry. messageID must be non-empty and stable across every
// retry of the same logical message. The handler must be idempotent or deduplicate
// this ID, available through AsyncMessageID(self) during delivery.
// It does not make Spawn, Kill, or synchronous calls retryable.
func ArgBaseAtomosRetryable(messageID string) ArgsForBaseAtomos {
	return argBaseAtomosRetryable{messageID: messageID}
}

// Task

// ArgTaskMark creates an argument that specifies a marking string for the task.
// 创建一个参数，指定任务的标记字符串。
// Example usage:
// self.Task().AddToAtomosQueue(func(taskID uint64) {}, atomos.ArgTaskMark("my_task_mark"))
func ArgTaskMark(mark string) ArgsForTask { return argTaskMark{mark: mark} }

// ArgTaskDelay creates an argument that specifies a delay duration before executing the task.
// 创建一个参数，指定在执行任务之前的延迟时间，即任务将在指定的延迟时间后执行。
// Example usage:
// self.Task().AddToAtomosQueue(func(taskID uint64) {}, atomos.ArgTaskDelay(2 * time.Second))
func ArgTaskDelay(duration time.Duration) ArgsForTask { return argTaskDelay{duration: duration} }

// ArgTaskLikeCrontab creates an argument that specifies a crontab-like schedule for the task.
// 创建一个参数，指定任务的类似crontab的调度计划。
// Example usage:
// self.Task().AddToAtomosQueue(func(taskID uint64) {}, atomos.ArgTaskLikeCrontab("0 0 * * *"))
func ArgTaskLikeCrontab(cron string) ArgsForTask { return argTaskLikeCrontab{cron: cron} }

// ArgTaskAppendToHead creates an argument that indicates the task should be appended to the head of the task queue.
// 创建一个参数，表示任务应添加到任务队列的头部。
// Example usage:
// self.Task().AddToAtomosQueue(func(taskID uint64) {}, atomos.ArgTaskAppendToHead())
func ArgTaskAppendToHead() ArgsForTask { return argTaskAppendToHead{} }

// ArgTaskCancelCallback creates an argument that holds a callback function to be called when a task is canceled.
// 创建一个参数，包含一个回调函数，当任务被取消时调用该函数。
// Example usage:
// self.Task().AddToAtomosQueue(func(taskID uint64) {}, atomos.ArgTaskCancelCallback(func(reason string) {}))
func ArgTaskCancelCallback(cb func(reason string)) ArgsForTask {
	return argTaskCancelCallback{callback: cb}
}

// ArgTaskRecoverFunc creates an argument that holds a recovery function to handle panics during task execution.
// 创建一个参数，包含一个恢复函数，用于处理任务执行过程中发生的panic。
// Example usage:
// self.Task().AddToAtomosQueue(func(taskID uint64) {}, atomos.ArgTaskRecoverFunc(func(r any) {}))
func ArgTaskRecoverFunc(recoverFunc func(r any)) ArgsForTask {
	return argTaskRecoverFunc{recoverFunc: recoverFunc}
}
