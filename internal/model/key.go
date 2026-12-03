package model

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LocalKey는 서버에서 로컬 모델을 호출할 때 쓸 키를 읽거나 처음 한 번 생성한다.
// 여러 프로세스가 함께 시작해도 먼저 생성한 키 파일을 공유하며, 비정상 종료로 비어 있거나
// 손상된 키 파일이 남아 있으면 임시 파일에서 원자적으로 교체해 복구한다.
func LocalKey(root string) (string, error) {
	path := filepath.Join(root, ".local-native/worker.key")
	dir := filepath.Dir(path)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	if existing, ok := readValidLocalKey(path); ok {
		return existing, nil
	}
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	key := hex.EncodeToString(b)

	tmp, e := os.CreateTemp(dir, ".worker.key-*")
	if e != nil {
		return "", e
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if e := tmp.Chmod(0600); e != nil {
		_ = tmp.Close()
		return "", e
	}
	if _, e := tmp.WriteString(key + "\n"); e != nil {
		_ = tmp.Close()
		return "", e
	}
	if e := tmp.Close(); e != nil {
		return "", e
	}
	// os.Link는 대상이 없을 때만 원자적으로 연결되므로, 동시 시작 시 선행 프로세스의 키를 보존한다.
	if e := os.Link(tmpPath, path); e == nil {
		return key, nil
	} else if !os.IsExist(e) {
		return "", e
	}
	for i := 0; i < 20; i++ {
		if existing, ok := readValidLocalKey(path); ok {
			return existing, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 대기 후에도 0바이트·손상 파일로 남아 있으면 새 키 파일로 원자적 교체해 복구한다.
	if e := os.Rename(tmpPath, path); e != nil {
		return "", errors.New("Invalid local worker key")
	}
	cleanupTmp = false
	if recovered, ok := readValidLocalKey(path); ok {
		return recovered, nil
	}
	return key, nil
}

func readValidLocalKey(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	key := strings.TrimSpace(string(data))
	if len(key) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(key); err != nil {
		return "", false
	}
	return key, true
}
