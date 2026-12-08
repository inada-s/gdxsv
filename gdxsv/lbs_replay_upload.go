package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gdxsv/gdxsv/proto"

	"cloud.google.com/go/storage"
	"go.uber.org/zap"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	pb "google.golang.org/protobuf/proto"
)

// POST /lbs/replay_upload?battle_code=<code>&session_id=<id> with the multipart file <battle_code>.pb.

const (
	replayUploadPrefix  = "replays/"
	replayUploadMaxSize = 32 << 20
	replayUploadMemory  = 1 << 20
	replayUploadTime    = 5 * time.Minute
)

var errReplayExists = errors.New("replay already uploaded")

// replayStorer keeps uploaded replays; replayStore is nil when uploads are off.
type replayStorer interface {
	// Put stores the object unless it exists (errReplayExists) and returns its public URL.
	Put(ctx context.Context, name string, r io.Reader) (string, error)
}

var replayStore replayStorer

// gcsReplayStore writes gzip encoded objects to a public GCS bucket.
type gcsReplayStore struct {
	bucketName string
	bucket     *storage.BucketHandle
}

func newGCSReplayStore(ctx context.Context, bucketName, keyPath string) (*gcsReplayStore, error) {
	var opts []option.ClientOption
	if keyPath != "" {
		opts = append(opts, option.WithAuthCredentialsFile(option.ServiceAccount, keyPath))
	}
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &gcsReplayStore{bucketName: bucketName, bucket: client.Bucket(bucketName)}, nil
}

func (s *gcsReplayStore) Put(ctx context.Context, name string, r io.Reader) (string, error) {
	obj := s.bucket.Object(name)
	url := "https://storage.googleapis.com/" + s.bucketName + "/" + name
	if _, err := obj.Attrs(ctx); err == nil {
		return url, errReplayExists
	} else if !errors.Is(err, storage.ErrObjectNotExist) {
		return "", fmt.Errorf("attrs: %w", err)
	}

	// DoesNotExist: a second upload racing this one fails instead of overwriting.
	// Cancelling wctx before Close aborts the upload: no partial object is created.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := obj.If(storage.Conditions{DoesNotExist: true}).NewWriter(wctx)
	w.ContentEncoding = "gzip"
	w.CacheControl = "no-transform"
	gw := gzip.NewWriter(w)
	_, err := io.Copy(gw, r)
	if err == nil {
		err = gw.Close()
	}
	if err != nil {
		cancel()
		_ = w.Close()
		if gcsPreconditionFailed(err) {
			return url, errReplayExists
		}
		return "", fmt.Errorf("copy: %w", err)
	}
	if err := w.Close(); err != nil {
		if gcsPreconditionFailed(err) {
			return url, errReplayExists
		}
		return "", fmt.Errorf("writer close: %w", err)
	}
	return url, nil
}

func gcsPreconditionFailed(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusPreconditionFailed
}

type replayUploadHandler struct {
	store   replayStorer
	setURL  func(battleCode, url string) error
	records func(battleCode string) ([]*BattleRecord, error)
	patches func() ([]*MPatch, error)
}

// 0: allowed.
// A battle with ggpo_session 0 (a player below replaySessionVersion) is not checked.
func (h *replayUploadHandler) uploadRefused(battleCode, session string) int {
	if battleCode == "" || strings.ContainsAny(battleCode, "/\\.") {
		return http.StatusBadRequest
	}
	records, err := h.records(battleCode)
	if err != nil {
		logger.Warn("replay_upload: GetBattleRecordsByCode failure", zap.String("battle_code", battleCode), zap.Error(err))
		return http.StatusInternalServerError
	}
	if len(records) == 0 {
		return http.StatusForbidden
	}
	if want := records[0].GgpoSession; want != 0 {
		id, err := strconv.ParseInt(session, 10, 64)
		if err != nil || id != int64(want) && id != int64(uint32(want)) {
			return http.StatusForbidden
		}
	}
	for _, rec := range records {
		if rec.ReplayURL != "" {
			return http.StatusConflict
		}
	}
	return 0
}

func (h *replayUploadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if h.store == nil {
		http.Error(w, "replay upload is disabled", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	queryCode := q.Get("battle_code")
	if queryCode != "" {
		if code := h.uploadRefused(queryCode, q.Get("session_id")); code != 0 {
			http.Error(w, http.StatusText(code), code)
			return
		}
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(replayUploadTime))
	r.Body = http.MaxBytesReader(w, r.Body, replayUploadMaxSize)
	if err := r.ParseMultipartForm(replayUploadMemory); err != nil {
		http.Error(w, "Unable to parse form", http.StatusBadRequest)
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()

	// the first file of the form, whatever its field name
	var fh *multipart.FileHeader
	for _, headers := range r.MultipartForm.File {
		if len(headers) > 0 {
			fh = headers[0]
			break
		}
	}
	if fh == nil {
		http.Error(w, "No file", http.StatusBadRequest)
		return
	}
	battleCode := strings.TrimSuffix(fh.Filename, ".pb")
	if battleCode == "" || battleCode == fh.Filename || strings.ContainsAny(battleCode, "/\\") {
		http.Error(w, "Invalid file name", http.StatusBadRequest)
		return
	}
	if queryCode != "" && battleCode != queryCode {
		http.Error(w, "Invalid file name", http.StatusBadRequest)
		return
	}
	if queryCode == "" {
		if code := h.uploadRefused(battleCode, q.Get("session_id")); code != 0 {
			http.Error(w, http.StatusText(code), code)
			return
		}
	}
	file, err := fh.Open()
	if err != nil {
		http.Error(w, "Unable to open file", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	patches, err := checkReplay(file, battleCode)
	if err != nil {
		logger.Warn("replay_upload: not a replay", zap.String("battle_code", battleCode), zap.Error(err))
		http.Error(w, "Not a replay", http.StatusBadRequest)
		return
	}
	if len(patches) != 0 {
		known, err := h.patches()
		if err != nil {
			logger.Warn("replay_upload: GetPatches failure", zap.String("battle_code", battleCode), zap.Error(err))
			http.Error(w, "Failed to check the patches", http.StatusInternalServerError)
			return
		}
		if p := unknownPatch(patches, known); p != nil {
			logger.Warn("replay_upload: unknown patch", zap.String("battle_code", battleCode), zap.String("patch", p.GetName()))
			http.Error(w, "Unknown patch", http.StatusBadRequest)
			return
		}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		http.Error(w, "Unable to read file", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	url, err := h.store.Put(ctx, replayUploadPrefix+fh.Filename, file)
	cancel()
	if errors.Is(err, errReplayExists) {
		// stored by an upload whose URL was not recorded (a failure, or it is racing this one): record it here
		records, rerr := h.records(battleCode)
		if rerr != nil {
			logger.Warn("replay_upload: GetBattleRecordsByCode failure", zap.String("battle_code", battleCode), zap.Error(rerr))
			http.Error(w, "Failed to find the battle", http.StatusInternalServerError)
			return
		}
		for _, rec := range records {
			if rec.ReplayURL != "" {
				http.Error(w, "Already uploaded", http.StatusConflict)
				return
			}
		}
	} else if err != nil {
		logger.Warn("replay_upload: store failure", zap.String("battle_code", battleCode), zap.Error(err))
		http.Error(w, "Failed to upload file", http.StatusInternalServerError)
		return
	}
	if err := h.setURL(battleCode, url); err != nil {
		logger.Warn("replay_upload: SetReplayURL failure", zap.String("battle_code", battleCode), zap.Error(err))
		http.Error(w, "Failed to record replay", http.StatusInternalServerError)
		return
	}
	logger.Info("replay uploaded", zap.String("battle_code", battleCode), zap.Int64("size", fh.Size))
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "File uploaded: %q (%v bytes)\n", fh.Filename, fh.Size)
}

var replaySessionVersion = "v1.11.3"

// A battle with a player below replaySessionVersion stores 0 so its replay still uploads unchecked.
func battleGgpoSession(b *LbsBattle, participants []*LbsPeer) (int32, error) {
	if b.SessionID == 0 {
		id, err := newP2PSessionID()
		if err != nil {
			return 0, err
		}
		b.SessionID = id
	}
	for _, p := range participants {
		if isOldFlycastVersion(p.PlatformInfo["flycast"], replaySessionVersion) {
			return 0, nil
		}
	}
	return b.SessionID, nil
}

var errNotReplay = errors.New("not a replay")

// checkReplay fails unless r is a series of protobuf fields starting with battle_code (field 3) = battleCode,
// the way a BattleLogFile is written; older clients write gdxsv_version_deprecated (field 2) before it.
// It returns the game patches (field 7) of the replay.
func checkReplay(r io.Reader, battleCode string) ([]*proto.GamePatch, error) {
	pr := bufio.NewReader(r)
	seenCode := false
	var patches []*proto.GamePatch
	for i := 0; ; i++ {
		tag, err := binary.ReadUvarint(pr)
		if err == io.EOF && seenCode {
			return patches, nil
		}
		if err != nil {
			return nil, fmt.Errorf("field %d tag: %w", i, err)
		}
		field, wire := tag>>3, tag&7
		isCode := !seenCode && field == 3 && wire == 2
		if field == 0 || !seenCode && !isCode && (i != 0 || field != 2 || wire != 2) {
			return nil, errNotReplay
		}
		switch wire {
		case 0:
			_, err = binary.ReadUvarint(pr)
		case 1:
			_, err = pr.Discard(8)
		case 5:
			_, err = pr.Discard(4)
		case 2:
			var n uint64
			if n, err = binary.ReadUvarint(pr); err != nil {
				break
			}
			if n > replayUploadMaxSize {
				return nil, errNotReplay
			}
			if isCode {
				if n != uint64(len(battleCode)) {
					return nil, errNotReplay
				}
				b := make([]byte, n)
				if _, err = io.ReadFull(pr, b); err == nil && string(b) != battleCode {
					return nil, errNotReplay
				}
				seenCode = true
				break
			}
			if field == 7 {
				b := make([]byte, n)
				if _, err = io.ReadFull(pr, b); err != nil {
					break
				}
				patch := new(proto.GamePatch)
				if pb.Unmarshal(b, patch) != nil {
					return nil, errNotReplay
				}
				patches = append(patches, patch)
				break
			}
			_, err = pr.Discard(int(n))
		default:
			return nil, errNotReplay
		}
		if err != nil {
			return nil, fmt.Errorf("field %d: %w", field, err)
		}
	}
}

// unknownPatch returns the first patch whose disk and codes are not those of a row of known, or nil.
func unknownPatch(patches []*proto.GamePatch, known []*MPatch) *proto.GamePatch {
	var knownPatches []*proto.GamePatch
	for _, m := range known {
		if p, err := convertGamePatch(m); err == nil {
			knownPatches = append(knownPatches, p)
		}
	}
	for _, p := range patches {
		found := false
		for _, k := range knownPatches {
			if p.GetGameDisk() == k.GetGameDisk() && sameCodes(p.GetCodes(), k.GetCodes()) {
				found = true
				break
			}
		}
		if !found {
			return p
		}
	}
	return nil
}

func sameCodes(a, b []*proto.GamePatchCode) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].GetSize() != b[i].GetSize() || a[i].GetAddress() != b[i].GetAddress() ||
			a[i].GetOriginal() != b[i].GetOriginal() || a[i].GetChanged() != b[i].GetChanged() {
			return false
		}
	}
	return true
}
