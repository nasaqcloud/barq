package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestListenServe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.sock")
	for range 2 { // الثانية: socket متبقٍ من تشغيل سابق
		ln, err := listenServe("unix:"+path, "0660")
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != 0o660 || fi.Mode()&os.ModeSocket == 0 {
			t.Fatalf("socket mode = %v, %v", fi.Mode(), err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
	}
	// ملف عادي في المسار لا يُحذف
	file := filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenServe("unix:"+file, "0660"); err == nil {
		t.Fatal("listened over a regular file")
	}
	if b, _ := os.ReadFile(file); string(b) != "keep" {
		t.Fatal("regular file was removed")
	}
	ln, err := listenServe("127.0.0.1:0", "0660")
	if err != nil || ln.Addr().Network() != "tcp" {
		t.Fatalf("tcp listener: %v", err)
	}
	ln.Close()
}
