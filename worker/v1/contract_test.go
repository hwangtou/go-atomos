//go:build beta

package workerv1

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestBetaWorkerDescriptor(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "worker.pb")
	cmd := exec.Command("protoc", "-I.", "--descriptor_set_out="+dest, "worker/v1/worker.proto")
	cmd.Dir = "../.."
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("protoc: %v %s", err, b)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(raw, &set); err != nil || len(set.File) != 1 || !proto.Equal(set.File[0], protodesc.ToFileDescriptorProto(File_worker_v1_worker_proto)) {
		t.Fatalf("worker Go bindings disagree with worker.proto: %v", err)
	}
}
