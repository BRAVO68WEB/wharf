package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/BRAVO68WEB/wharf/internal/db"
	"github.com/BRAVO68WEB/wharf/internal/storage"
)

// statusClientClosedRequest is the status for a caller that went away
// mid-chunk. It is not a registry failure: monitors must not page on it,
// and it must not be a 500.
const statusClientClosedRequest = 499

// statusUpload answers 204 with the session Location and the received range,
// the resume probe the chunked protocol allows.
func (h *UploadHandler) statusUpload(w http.ResponseWriter, r *http.Request) {
	defer h.gate.lock(chi.URLParam(r, "uuid"))()
	sess, _, ok := h.loadSession(w, r)
	if !ok {
		return
	}
	writeSession(w, RepoName(r), sess.Uuid, sess.Offset, http.StatusNoContent)
}

// patchUpload appends one chunk to the spool file. With a Content-Range the
// chunk must continue exactly at the current end. A range that ends on the
// last committed byte is an idempotent retry and writes nothing. A range
// that starts past the offset, or that ends before it, is out of order:
// 416, and the session stays resumable. Without a range the chunk appends
// at the committed end, after a torn tail from an interrupted write is
// discarded.
func (h *UploadHandler) patchUpload(w http.ResponseWriter, r *http.Request) {
	h.appendChunk(w, r, false)
}

// putUpload appends the final chunk (if any) and commits the blob. The digest
// query parameter is the content address the spool file must hash to.
func (h *UploadHandler) putUpload(w http.ResponseWriter, r *http.Request) {
	h.appendChunk(w, r, true)
}

// cancelUpload drops the session and its spool file.
func (h *UploadHandler) cancelUpload(w http.ResponseWriter, r *http.Request) {
	defer h.gate.lock(chi.URLParam(r, "uuid"))()
	sess, _, ok := h.loadSession(w, r)
	if !ok {
		return
	}
	h.discardSession(r, sess)
	w.WriteHeader(http.StatusNoContent)
}

// appendChunk streams the request body onto the session spool file and, when
// commit is set, moves the result into blob storage under the ?digest=
// content address. The per-upload lock covers the read of the offset and the
// write, so two chunks for the same session cannot interleave.
func (h *UploadHandler) appendChunk(w http.ResponseWriter, r *http.Request, commit bool) {
	defer h.gate.lock(chi.URLParam(r, "uuid"))()
	sess, name, ok := h.loadSession(w, r)
	if !ok {
		return
	}

	digest := ""
	if commit {
		digest = r.URL.Query().Get("digest")
		if !ValidDigest(digest) {
			WriteError(w, storage.NewError(storage.ErrorCodeDigestInvalid,
				"the digest parameter is required and must be well-formed"))
			return
		}
	}

	body := h.boundedBody(w, r)
	if body == nil {
		return
	}
	offset, received, err := h.appendToSpool(r, sess, body)
	if err != nil {
		var errRange *errChunkRange
		switch {
		case errors.As(err, &errRange):
			writeSession(w, name, sess.Uuid, sess.Offset, http.StatusRequestedRangeNotSatisfiable)
		case errors.Is(err, errUploadGone):
			h.logUpload(name, sess.Uuid, received, err, false)
			WriteError(w, storage.NewError(storage.ErrorCodeBlobUploadUnknown, "blob upload unknown to the registry"))
		default:
			h.failUpload(w, name, sess.Uuid, received, err)
		}
		return
	}
	if !commit && offset == sess.Offset {
		writeSession(w, name, sess.Uuid, offset, http.StatusAccepted)
		return
	}
	if err := h.q.UpdateUploadProgress(r.Context(), db.UpdateUploadProgressParams{
		Uuid:   sess.Uuid,
		Digest: digest,
		Offset: offset,
		Size:   offset,
	}); err != nil {
		h.failUpload(w, name, sess.Uuid, received, err)
		return
	}

	if !commit {
		writeSession(w, name, sess.Uuid, offset, http.StatusAccepted)
		return
	}
	h.commit(w, r, name, sess, digest)
}

// commit streams the spool file into blob storage. storage.Put re-hashes and
// verifies the content, so a digest mismatch destroys the session without a
// readable blob appearing anywhere.
func (h *UploadHandler) commit(w http.ResponseWriter, r *http.Request, name string, sess db.Upload, digest string) {
	f, err := os.Open(sess.TempPath)
	if err != nil {
		h.failUpload(w, name, sess.Uuid, sess.Offset, err)
		return
	}
	defer f.Close()

	if _, err := h.store.Put(r.Context(), digest, f); err != nil {
		if clientDisconnect(err) {
			h.failUpload(w, name, sess.Uuid, sess.Offset, err)
			return
		}
		h.discardSession(r, sess)
		if errors.Is(err, storage.ErrBlobInvalid) {
			WriteError(w, storage.NewError(storage.ErrorCodeDigestInvalid,
				"provided digest did not match the uploaded content"))
			return
		}
		h.logUpload(name, sess.Uuid, sess.Offset, err, false)
		WriteError(w, StorageError(err))
		return
	}
	repo, err := db.EnsureRepository(r.Context(), h.q, name)
	if err != nil {
		h.logUpload(name, sess.Uuid, sess.Offset, err, false)
		WriteError(w, internalFailure())
		return
	}
	if err := h.q.AddBlobRef(r.Context(), db.AddBlobRefParams{Digest: digest, RepoID: repo.ID}); err != nil {
		h.logUpload(name, sess.Uuid, sess.Offset, err, false)
		WriteError(w, internalFailure())
		return
	}
	h.discardSession(r, sess)
	writeBlobCreated(w, name, digest)
}

// appendToSpool writes one chunk at the session's committed end and returns
// the new end plus how many bytes of this request landed in the spool.
// A Content-Range is an idempotent retry only when it ends on the last
// committed byte (a repeat of the upload so far, or of the chunk that
// reached it) and then writes nothing. A range that ends earlier is an
// out-of-order rewind: the conformance suite resends an earlier chunk
// after later chunks have landed, and that must be 416. A range that does
// not start at the committed end also fails with errChunkRange and leaves
// the session untouched. A missing range appends at the committed end,
// after any torn tail from an interrupted write has been discarded. On a
// short write the file is truncated back to the committed end so the retry
// does not duplicate those bytes.
func (h *UploadHandler) appendToSpool(r *http.Request, sess db.Upload, body io.Reader) (int64, int64, error) {
	var cr contentRange
	hasRange := false
	if raw := r.Header.Get("Content-Range"); raw != "" {
		parsed, ok := parseContentRange(raw)
		if !ok {
			return sess.Offset, 0, &errChunkRange{want: sess.Offset}
		}
		cr = parsed
		hasRange = true
		// end is inclusive, so end+1 == offset means the range finishes on
		// the last committed byte. A shorter range is a rewind, not a retry.
		if cr.hasEnd && sess.Offset > 0 && cr.end+1 == sess.Offset && cr.start < sess.Offset {
			if err := repairSpool(sess.TempPath, sess.Offset); err != nil {
				return sess.Offset, 0, err
			}
			return sess.Offset, 0, nil
		}
		if cr.start != sess.Offset {
			return sess.Offset, 0, &errChunkRange{want: sess.Offset}
		}
	}

	f, err := os.OpenFile(sess.TempPath, os.O_RDWR, 0)
	if err != nil {
		return sess.Offset, 0, errUploadGone
	}
	defer f.Close()
	if err := alignSpool(f, sess.Offset); err != nil {
		return sess.Offset, 0, err
	}
	if _, err := f.Seek(sess.Offset, io.SeekStart); err != nil {
		return sess.Offset, 0, err
	}
	n, err := io.Copy(f, body)
	if err != nil {
		if terr := f.Truncate(sess.Offset); terr != nil {
			return sess.Offset, n, fmt.Errorf("rewind upload spool: %w (after %v)", terr, err)
		}
		return sess.Offset, n, err
	}
	if hasRange && cr.hasEnd && n != cr.end-cr.start+1 {
		if terr := f.Truncate(sess.Offset); terr != nil {
			return sess.Offset, n, fmt.Errorf("rewind upload spool: %w", terr)
		}
		return sess.Offset, n, &errChunkRange{want: sess.Offset}
	}
	return sess.Offset + n, n, nil
}

// repairSpool opens the spool and drops any uncommitted tail past offset.
func repairSpool(path string, offset int64) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errUploadGone
		}
		return err
	}
	defer f.Close()
	return alignSpool(f, offset)
}

// alignSpool makes the spool end at the committed offset. A longer file is
// a torn chunk and is truncated. A shorter file has lost committed bytes.
func alignSpool(f *os.File, offset int64) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() == offset {
		return nil
	}
	if info.Size() < offset {
		return fmt.Errorf("upload spool shorter than committed offset %d", offset)
	}
	return f.Truncate(offset)
}

// loadSession resolves the addressed upload session against its repository
// and reaps it once expired. ok is false after the error response is written.
func (h *UploadHandler) loadSession(w http.ResponseWriter, r *http.Request) (db.Upload, string, bool) {
	name, ok := uploadName(w, r)
	if !ok {
		return db.Upload{}, "", false
	}
	uuid := chi.URLParam(r, "uuid")
	sess, err := h.q.GetUpload(r.Context(), uuid)
	if errors.Is(err, sql.ErrNoRows) {
		WriteError(w, storage.NewError(storage.ErrorCodeBlobUploadUnknown, "blob upload unknown to the registry"))
		return db.Upload{}, "", false
	}
	if err != nil {
		WriteError(w, internalFailure())
		return db.Upload{}, "", false
	}
	repo, err := h.q.GetRepositoryByName(r.Context(), name)
	if err != nil || repo.ID != sess.RepoID || sess.ExpiresAt <= time.Now().Unix() {
		h.discardSession(r, sess)
		WriteError(w, storage.NewError(storage.ErrorCodeBlobUploadUnknown, "blob upload unknown to the registry"))
		return db.Upload{}, "", false
	}
	return sess, name, true
}

// discardSession drops the session row and spool file. Best effort: both are
// garbage even if one removal fails.
func (h *UploadHandler) discardSession(r *http.Request, sess db.Upload) {
	if err := h.q.DeleteUpload(r.Context(), sess.Uuid); err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("registry: upload session delete failed", "uuid", sess.Uuid, "error", err)
	}
	if sess.TempPath != "" {
		if err := os.Remove(sess.TempPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("registry: upload spool cleanup failed", "uuid", sess.Uuid, "error", err)
		}
	}
}

// uploadName validates the repository name of an upload route.
func uploadName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := RepoName(r)
	if !ValidName(name) {
		WriteError(w, storage.NewError(storage.ErrorCodeNameInvalid, "invalid repository name"))
		return "", false
	}
	return name, true
}

// errChunkRange reports a chunk that does not continue at the session end.
type errChunkRange struct{ want int64 }

func (e *errChunkRange) Error() string {
	return fmt.Sprintf("chunk does not continue at offset %d", e.want)
}

var errUploadGone = errors.New("upload spool file gone")

// contentRange is the start and inclusive end of a Content-Range header.
// hasEnd is false for an open range such as "0-".
type contentRange struct {
	start  int64
	end    int64
	hasEnd bool
}

// parseContentRange reads a "0-99", "bytes=0-99", or "bytes 0-99/100" range.
// The chunked protocol uses the plain form. The total after "/" is ignored.
func parseContentRange(raw string) (contentRange, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "bytes=")
	s = strings.TrimPrefix(s, "bytes ")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	startSpec, endSpec, found := strings.Cut(strings.TrimSpace(s), "-")
	if !found {
		return contentRange{}, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startSpec), 10, 64)
	if err != nil || start < 0 {
		return contentRange{}, false
	}
	cr := contentRange{start: start}
	endSpec = strings.TrimSpace(endSpec)
	if endSpec == "" || endSpec == "*" {
		return cr, true
	}
	end, err := strconv.ParseInt(endSpec, 10, 64)
	if err != nil || end < start {
		return contentRange{}, false
	}
	cr.end = end
	cr.hasEnd = true
	return cr, true
}

// failUpload logs err and answers 499 for a client disconnect, 500 otherwise.
func (h *UploadHandler) failUpload(w http.ResponseWriter, repo, uuid string, received int64, err error) {
	client := clientDisconnect(err)
	h.logUpload(repo, uuid, received, err, client)
	if client {
		WriteErrorStatus(w, statusClientClosedRequest, storage.NewError(
			storage.ErrorCodeBlobUploadInvalid, "upload interrupted"))
		return
	}
	WriteError(w, internalFailure())
}

// logUpload records an upload failure with the fields operators need to tell
// a dropped client from a registry fault.
func (h *UploadHandler) logUpload(repo, uuid string, received int64, err error, client bool) {
	msg := "registry: upload failed"
	level := slog.LevelError
	if client {
		msg = "registry: upload aborted by client"
		level = slog.LevelWarn
	}
	slog.Log(context.Background(), level, msg,
		"upload_uuid", uuid,
		"repo", repo,
		"bytes_received", received,
		"err", err,
	)
}

// clientDisconnect reports a caller that went away while a chunk was read.
func clientDisconnect(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}
