package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/objectpath"
)

// SerializedFact is a gob-encoded go/analysis object or package fact addressed by objectpath.
type SerializedFact struct {
	Analyzer   string          `json:"analyzer"`
	ObjectPath objectpath.Path `json:"object_path,omitempty"`
	FactType   string          `json:"fact_type"`
	Payload    []byte          `json:"payload"`
}

// PackageFactBundle stores all exported facts for one compiled package action.
type PackageFactBundle struct {
	PkgPath  string           `json:"pkg_path"`
	ActionID string           `json:"action_id,omitempty"`
	Facts    []SerializedFact `json:"facts"`
}

type factLookupKey struct {
	analyzer   string
	objectPath objectpath.Path
	factType   string
}

type indexedFactBundle struct {
	bundle PackageFactBundle
	index  map[factLookupKey][]byte
}

func indexBundle(b PackageFactBundle) *indexedFactBundle {
	idx := make(map[factLookupKey][]byte, len(b.Facts))
	for _, f := range b.Facts {
		k := factLookupKey{
			analyzer:   f.Analyzer,
			objectPath: f.ObjectPath,
			factType:   f.FactType,
		}
		idx[k] = f.Payload
	}
	return &indexedFactBundle{bundle: b, index: idx}
}

// FactStore holds cross-package facts in memory and persists them to cacheDir so
// incremental builds after daemon shutdown retain dependency facts.
type FactStore struct {
	cacheDir string

	mu     sync.RWMutex
	byKey  map[string]*indexedFactBundle // key = pkgPath + "@" + actionID (or pkgPath when actionID == "")
	byPath map[string]*indexedFactBundle // latest bundle for pkgPath (fallback when actionID unknown)
}

func NewFactStore(cacheDir string) *FactStore {
	return &FactStore{
		cacheDir: cacheDir,
		byKey:    make(map[string]*indexedFactBundle),
		byPath:   make(map[string]*indexedFactBundle),
	}
}

func factKey(pkgPath, actionID string) string {
	if actionID == "" {
		return pkgPath
	}
	return pkgPath + "@" + actionID
}

func (fs *FactStore) diskPath(key string) string {
	if fs.cacheDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(fs.cacheDir, hex.EncodeToString(sum[:16])+".facts")
}

// Put stores a package's exported facts in memory and persists them atomically to disk.
func (fs *FactStore) Put(bundle PackageFactBundle) error {
	ib := indexBundle(bundle)
	k := factKey(bundle.PkgPath, bundle.ActionID)

	fs.mu.Lock()
	fs.byKey[k] = ib
	fs.byPath[bundle.PkgPath] = ib
	fs.mu.Unlock()

	if fs.cacheDir == "" {
		return nil
	}
	if err := os.MkdirAll(fs.cacheDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(bundle)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(fs.diskPath(k), data); err != nil {
		return err
	}
	// Also write fallback by pkgPath when actionID is non-empty so direct callers without
	// buildID still benefit, while actionID-keyed lookups always take precedence.
	if bundle.ActionID != "" {
		_ = writeFileAtomic(fs.diskPath(bundle.PkgPath), data)
	}
	return nil
}

// Get retrieves a package's fact bundle from memory or disk cache.
func (fs *FactStore) Get(pkgPath, actionID string) *indexedFactBundle {
	k := factKey(pkgPath, actionID)

	fs.mu.RLock()
	if ib, ok := fs.byKey[k]; ok {
		fs.mu.RUnlock()
		return ib
	}
	fs.mu.RUnlock()

	// Try disk cache for the exact (pkgPath, actionID) key.
	if ib := fs.loadFromDisk(k); ib != nil {
		fs.mu.Lock()
		fs.byKey[k] = ib
		if _, exists := fs.byPath[pkgPath]; !exists {
			fs.byPath[pkgPath] = ib
		}
		fs.mu.Unlock()
		return ib
	}

	// Fallback to pkgPath-only lookup only when actionID is empty.
	if actionID == "" {
		fs.mu.RLock()
		ib := fs.byPath[pkgPath]
		fs.mu.RUnlock()
		if ib != nil {
			return ib
		}
		if ib := fs.loadFromDisk(pkgPath); ib != nil {
			fs.mu.Lock()
			fs.byPath[pkgPath] = ib
			fs.mu.Unlock()
			return ib
		}
	}

	return nil
}

func (fs *FactStore) loadFromDisk(key string) *indexedFactBundle {
	p := fs.diskPath(key)
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var b PackageFactBundle
	if err := json.Unmarshal(data, &b); err != nil {
		return nil
	}
	return indexBundle(b)
}

func writeFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".facts-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func factTypeName(f analysis.Fact) string {
	return reflect.TypeOf(f).String()
}

func encodeFactGob(f analysis.Fact) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(f); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeFactGob(payload []byte, ptr analysis.Fact) bool {
	if len(payload) == 0 {
		return false
	}
	return gob.NewDecoder(bytes.NewReader(payload)).Decode(ptr) == nil
}

// pkgFactSession manages ExportObjectFact / ImportObjectFact for one package analysis run.
type pkgFactSession struct {
	pkg          *types.Package
	store        *FactStore
	pkgActionIDs map[string]string // dep pkgPath -> actionID (from .a buildID)

	mu           sync.Mutex
	encoders     map[*types.Package]*objectpath.Encoder
	localObj     map[localFactKey]analysis.Fact
	localPkg     map[localPkgFactKey]analysis.Fact
	exportedList []SerializedFact
}

type localFactKey struct {
	analyzer string
	obj      types.Object
	factType string
}

type localPkgFactKey struct {
	analyzer string
	factType string
}

func newPkgFactSession(pkg *types.Package, store *FactStore, pkgActionIDs map[string]string) *pkgFactSession {
	return &pkgFactSession{
		pkg:          pkg,
		store:        store,
		pkgActionIDs: pkgActionIDs,
		encoders:     make(map[*types.Package]*objectpath.Encoder),
		localObj:     make(map[localFactKey]analysis.Fact),
		localPkg:     make(map[localPkgFactKey]analysis.Fact),
	}
}

func (s *pkgFactSession) encoderFor(pkg *types.Package) *objectpath.Encoder {
	if enc, ok := s.encoders[pkg]; ok {
		return enc
	}
	enc := new(objectpath.Encoder)
	s.encoders[pkg] = enc
	return enc
}

func (s *pkgFactSession) exportObjectFact(analyzerName string, obj types.Object, fact analysis.Fact) {
	if obj == nil || fact == nil || obj.Pkg() != s.pkg {
		return
	}
	ft := factTypeName(fact)
	payload, err := encodeFactGob(fact)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localObj[localFactKey{analyzer: analyzerName, obj: obj, factType: ft}] = fact

	enc := s.encoderFor(s.pkg)
	op, err := enc.For(obj)
	if err != nil {
		// Unexported or non-canonical objects cannot be referenced by downstream packages.
		return
	}
	s.exportedList = append(s.exportedList, SerializedFact{
		Analyzer:   analyzerName,
		ObjectPath: op,
		FactType:   ft,
		Payload:    payload,
	})
}

func (s *pkgFactSession) importObjectFact(analyzerName string, obj types.Object, ptr analysis.Fact) bool {
	if obj == nil || ptr == nil {
		return false
	}
	depPkg := obj.Pkg()
	if depPkg == nil {
		return false
	}
	ft := factTypeName(ptr)

	// Intra-package fact lookup.
	if depPkg == s.pkg {
		s.mu.Lock()
		f, ok := s.localObj[localFactKey{analyzer: analyzerName, obj: obj, factType: ft}]
		s.mu.Unlock()
		if !ok {
			return false
		}
		payload, err := encodeFactGob(f)
		if err != nil {
			return false
		}
		return decodeFactGob(payload, ptr)
	}

	// Cross-package fact lookup via FactStore (in-memory or disk cache).
	actionID := s.pkgActionIDs[depPkg.Path()]
	ib := s.store.Get(depPkg.Path(), actionID)
	if ib == nil {
		return false
	}

	s.mu.Lock()
	enc := s.encoderFor(depPkg)
	op, err := enc.For(obj)
	s.mu.Unlock()
	if err != nil {
		return false
	}

	payload, ok := ib.index[factLookupKey{
		analyzer:   analyzerName,
		objectPath: op,
		factType:   ft,
	}]
	if !ok {
		return false
	}
	return decodeFactGob(payload, ptr)
}

func (s *pkgFactSession) exportPackageFact(analyzerName string, fact analysis.Fact) {
	if fact == nil {
		return
	}
	ft := factTypeName(fact)
	payload, err := encodeFactGob(fact)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localPkg[localPkgFactKey{analyzer: analyzerName, factType: ft}] = fact
	s.exportedList = append(s.exportedList, SerializedFact{
		Analyzer: analyzerName,
		FactType: ft,
		Payload:  payload,
	})
}

func (s *pkgFactSession) importPackageFact(analyzerName string, pkg *types.Package, ptr analysis.Fact) bool {
	if pkg == nil || ptr == nil {
		return false
	}
	ft := factTypeName(ptr)
	if pkg == s.pkg {
		s.mu.Lock()
		f, ok := s.localPkg[localPkgFactKey{analyzer: analyzerName, factType: ft}]
		s.mu.Unlock()
		if !ok {
			return false
		}
		payload, err := encodeFactGob(f)
		if err != nil {
			return false
		}
		return decodeFactGob(payload, ptr)
	}
	actionID := s.pkgActionIDs[pkg.Path()]
	ib := s.store.Get(pkg.Path(), actionID)
	if ib == nil {
		return false
	}
	payload, ok := ib.index[factLookupKey{
		analyzer: analyzerName,
		factType: ft,
	}]
	if !ok {
		return false
	}
	return decodeFactGob(payload, ptr)
}

func (s *pkgFactSession) allObjectFacts(analyzerName string) []analysis.ObjectFact {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []analysis.ObjectFact
	for k, f := range s.localObj {
		if k.analyzer == analyzerName {
			out = append(out, analysis.ObjectFact{Object: k.obj, Fact: f})
		}
	}
	return out
}

func (s *pkgFactSession) allPackageFacts(analyzerName string) []analysis.PackageFact {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []analysis.PackageFact
	for k, f := range s.localPkg {
		if k.analyzer == analyzerName {
			out = append(out, analysis.PackageFact{Package: s.pkg, Fact: f})
		}
	}
	return out
}

func (s *pkgFactSession) bundle(actionID string) PackageFactBundle {
	s.mu.Lock()
	defer s.mu.Unlock()
	facts := make([]SerializedFact, len(s.exportedList))
	copy(facts, s.exportedList)
	return PackageFactBundle{
		PkgPath:  s.pkg.Path(),
		ActionID: actionID,
		Facts:    facts,
	}
}
