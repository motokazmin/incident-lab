package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	sessionPrefix = "shop:auth:session:"
	refreshPrefix = "shop:auth:refresh:"
	sessionTTL    = 24 * time.Hour
)

type Session struct {
	SID       string `json:"sid"`
	UserID    int    `json:"user_id"`
	Device    string `json:"device"`
	CreatedAt int64  `json:"created_at"`
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.rdb.Ping(ctx).Err(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "redis unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) getSession(w http.ResponseWriter, r *http.Request) {
	s.serveToken(w, r, sessionPrefix)
}

func (s *server) getRefresh(w http.ResponseWriter, r *http.Request) {
	s.serveToken(w, r, refreshPrefix)
}

func (s *server) serveToken(w http.ResponseWriter, r *http.Request, prefix string) {
	sid := r.PathValue("sid")
	if sid == "" || strings.ContainsAny(sid, " \t\r\n*") {
		writeError(w, http.StatusBadRequest, "bad sid")
		return
	}

	sess, err := s.readToken(r.Context(), prefix+sid)
	if errors.Is(err, redis.Nil) {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		log.Printf("read %s%s: %v", prefix, sid, err)
		writeError(w, http.StatusServiceUnavailable, "redis error")
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

func (s *server) createSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID int    `json:"user_id"`
		Device string `json:"device"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID <= 0 {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Device == "" {
		req.Device = "web"
	}

	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		writeError(w, http.StatusInternalServerError, "rand error")
		return
	}
	sess := Session{
		SID:       fmt.Sprintf("u%d-%s", req.UserID, hex.EncodeToString(rnd[:])),
		UserID:    req.UserID,
		Device:    req.Device,
		CreatedAt: time.Now().UnixMilli(),
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "marshal error")
		return
	}

	pipe := s.rdb.Pipeline()
	pipe.Set(r.Context(), sessionPrefix+sess.SID, raw, sessionTTL)
	pipe.Set(r.Context(), refreshPrefix+sess.SID, raw, sessionTTL)
	if _, err := pipe.Exec(r.Context()); err != nil {
		log.Printf("create session u%d: %v", req.UserID, err)
		writeError(w, http.StatusServiceUnavailable, "redis error")
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

func (s *server) logoutAll(w http.ResponseWriter, r *http.Request) {
	uid, err := strconv.Atoi(r.PathValue("uid"))
	if err != nil || uid <= 0 {
		writeError(w, http.StatusBadRequest, "bad user id")
		return
	}

	deleted, err := s.revokeUserSessions(r.Context(), uid)
	if err != nil {
		log.Printf("logout-all u%d: %v", uid, err)
		writeError(w, http.StatusServiceUnavailable, "redis error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"user_id": uid, "revoked": deleted})
}

func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	pattern := fmt.Sprintf("shop:auth:*:u%d-*", uid)
	keys, err := s.rdb.Keys(ctx, pattern).Result()
	if err != nil {
		return 0, err
	}
	if len(keys) == 0 {
		return 0, nil
	}
	if err := s.rdb.Del(ctx, keys...).Err(); err != nil {
		return 0, err
	}
	return len(keys), nil
}
