package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

func (l *library) cachePath(id string) string {
	return filepath.Join(l.cacheDir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(id))))
}

// The cloud manifest is authoritative, even on restart. A failed sync may
// leave useful individual records, but can't make them visible to tools.
func (l *library) cachedRecipe(id, hash string) record {
	if l.cacheDir == "" {
		return nil
	}
	b, err := os.ReadFile(l.cachePath(id))
	if err != nil {
		return nil
	}
	var r record
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&r) != nil || r.str("uid") != id || r.str("hash") != hash {
		return nil
	}
	return r
}

func (l *library) cacheRecipe(r record) {
	if l.cacheDir == "" {
		return
	}
	f, err := os.CreateTemp(l.cacheDir, ".recipe-")
	if err == nil {
		defer os.Remove(f.Name())
		err = json.NewEncoder(f).Encode(publicRecipe(r))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(f.Name(), l.cachePath(r.str("uid")))
		}
	}
	if err != nil {
		log.Printf("cannot cache recipe on disk: %v", err)
	}
}
