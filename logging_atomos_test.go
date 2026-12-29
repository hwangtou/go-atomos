package atomos

import (
	"strings"
	"testing"
	"time"
)

type countingLogSink struct {
	*testLogging
	allocations chan int
}

func (s *countingLogSink) WriteAccessLog(msg string) {
	if strings.Contains(msg, "This is a test log message.") {
		// Sample inside the handler, before the mailbox can release this mail.
		s.allocations <- getAllocMailDebugNum()
	}
	s.testLogging.WriteAccessLog(msg)
}

func TestLoggingAtomos_SmokeTest(t *testing.T) {
	defer allocMailUsingPool.Store(allocMailUsingPool.Swap(false))
	defer allocMailDebug.Store(allocMailDebug.Swap(true))
	clearAllocMailDebugMap()

	sink := &countingLogSink{newTestLogging(t), make(chan int, 1)}
	logging := &loggingAtomos{}
	if err := logging.init(sink); err != nil {
		t.Fatalf("failed to init logging: %v", err)
	}
	logging.PushLogging(nil, LogLevel_Info, "This is a test log message.")
	// Observe delivery before allocating the separate stop command.
	select {
	case n := <-sink.allocations:
		if n != 1 {
			t.Errorf("expected 1 allocated mail during delivery, got %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Error("log message was not delivered")
	}
	logging.stop()
	waitMailboxGoroutineExit(logging.logBox, 5*time.Second)
	if n := getAllocMailDebugNum(); n != 0 {
		t.Fatalf("expected 0 allocated mails after exit, got %d", n)
	}
}
