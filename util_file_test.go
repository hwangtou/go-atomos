package atomos

import (
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUtilFileCreateFileThenCreateFileTruncate(t *testing.T) {
	now := time.Now()
	tmpTestFilepath := path.Join(os.TempDir(), "go-atomos-test-"+now.Format("20060102150405"))

	defer func() {
		// Clean up
		if er := os.Remove(tmpTestFilepath); er != nil {
			t.Fatalf("UtilFileCreateFile() cleanup = %v, want %v", er, nil)
		}
	}()

	// Test create file truncate
	f, er := os.OpenFile(tmpTestFilepath, os.O_CREATE|os.O_WRONLY, 0664)
	if er != nil {
		t.Fatalf("UtilFileCreateFile() setup = %v, want %v", er, nil)
	}
	f.Write([]byte("testdata"))
	f.Close()

	fTruncate, er := os.OpenFile(tmpTestFilepath, os.O_TRUNC, 0664)
	if er != nil {
		t.Fatalf("UtilFileCreateFile() = %v, want %v", er, nil)
	}
	bufTruncate, er := io.ReadAll(fTruncate)
	if er != nil {
		t.Fatalf("UtilFileCreateFile() = %v, want %v", er, nil)
	}
	if len(bufTruncate) != 0 {
		t.Errorf("UtilFileCreateFile() = %v, want %v", string(bufTruncate), "")
	}
	fTruncate.Close()
}

func TestUtilFileCreateFileThenCreateFileExclusiveFailed(t *testing.T) {
	now := time.Now()
	tmpTestFilepath := path.Join(os.TempDir(), "go-atomos-test-"+now.Format("20060102150405"))

	defer func() {
		// Clean up
		if er := os.Remove(tmpTestFilepath); er != nil {
			t.Fatalf("UtilFileCreateFile() cleanup = %v, want %v", er, nil)
		}
	}()

	// Test create file exclusive failed
	f, er := os.OpenFile(tmpTestFilepath, os.O_CREATE|os.O_EXCL, 0664)
	if er != nil {
		t.Fatalf("UtilFileCreateFile() setup = %v, want %v", er, nil)
	}
	f.Close()

	fExcl, er := os.OpenFile(tmpTestFilepath, os.O_CREATE|os.O_EXCL, 0664)
	if er == nil {
		t.Errorf("UtilFileCreateFile() = %v, want %v", er, "error")
	}
	if fExcl != nil {
		t.Errorf("UtilFileCreateFile() = %v, want %v", fExcl, "error")
	}
}

func TestUtilFileEnsureDirectory(t *testing.T) {
	type args struct {
		dir            string
		perm           os.FileMode
		ensureWritable bool

		prev, post func()
	}
	tests := []struct {
		name    string
		args    args
		wantErr string
	}{
		{
			name: "Test utilFileEnsureDirectory",
			args: args{
				dir:            path.Join(os.TempDir(), "test"),
				perm:           0774,
				ensureWritable: true,
			},
			wantErr: "",
		},
		{
			name: "Test utilFileEnsureDirectory",
			args: args{
				dir:            path.Join(os.TempDir(), "test"),
				perm:           0774,
				ensureWritable: false,
			},
			wantErr: "",
		},
		{
			name: "Test utilFileEnsureDirectory file exists",
			args: args{
				dir:            path.Join(os.TempDir(), "test"),
				perm:           0774,
				ensureWritable: true,
				prev: func() {
					if er := os.MkdirAll(path.Join(os.TempDir(), "test"), 0774); er != nil {
						t.Errorf("utilFileEnsureDirectory() = %v, want %v", er, nil)
					}
				},
			},
		},
		{
			name: "Test utilFileEnsureDirectory file exists and is not directory",
			args: args{
				dir:            path.Join(os.TempDir(), "test"),
				perm:           0774,
				ensureWritable: true,
				prev: func() {
					if er := os.WriteFile(path.Join(os.TempDir(), "test"), []byte{}, 0774); er != nil {
						t.Errorf("utilFileEnsureDirectory() = %v, want %v", er, nil)
					}
				},
			},
			wantErr: "utilFileEnsureDirectory: utilPath is not directory. dir=",
		},
		{
			name: "Test utilFileEnsureDirectory permission denied",
			args: args{
				dir:            path.Join(os.TempDir(), "test"),
				perm:           0664,
				ensureWritable: true,
			},
			wantErr: "utilFileEnsureDirectory: Directory write test failed. dir=",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.args.prev != nil {
				tt.args.prev()
			}

			got := utilFileEnsureDirectory(tt.args.dir, tt.args.perm, tt.args.ensureWritable)
			if got == nil {
				if tt.wantErr != "" {
					t.Errorf("utilFileEnsureDirectory() = %v, want %v", got, tt.wantErr)
				}
			} else {
				if tt.wantErr == "" {
					t.Errorf("utilFileEnsureDirectory() = %v, want %v", got, nil)
				} else if !strings.Contains(got.Error(), tt.wantErr) {
					t.Errorf("utilFileEnsureDirectory() = %v, want %v", got, tt.wantErr)
				}
			}
			if er := os.RemoveAll(tt.args.dir); er != nil {
				t.Errorf("utilFileEnsureDirectory() = %v, want %v", er, nil)
			}

			if tt.args.post != nil {
				tt.args.post()
			}
		})
	}
}

func TestUtilFileGetDirectorySize(t *testing.T) {
	for _, count := range []int{0, 10} {
		t.Run(strconv.Itoa(count)+" files", func(t *testing.T) {
			dir := t.TempDir()
			for i := 0; i < count; i++ {
				if err := os.WriteFile(path.Join(dir, strconv.Itoa(i)), make([]byte, 1000), 0600); err != nil {
					t.Fatal(err)
				}
			}
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			// Directory metadata size varies with the filesystem and entry count.
			want := info.Size() + int64(count)*1000
			if got, err := utilFileGetDirectorySize(dir); err != nil || got != want {
				t.Fatalf("size = %d, err = %v, want %d", got, err, want)
			}
		})
	}
}
