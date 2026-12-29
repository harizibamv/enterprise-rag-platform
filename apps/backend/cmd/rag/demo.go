package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/server"
)

const demoQuestion = "What is the monsoon surcharge limit for partner restaurants?"

type demoAnswer struct {
	Answer    string `json:"answer"`
	Status    string `json:"status"`
	Citations []struct {
		Marker  string `json:"marker"`
		Title   string `json:"title"`
		Version int    `json:"version"`
	} `json:"citations"`
}

type demoRun struct {
	api    string
	out    io.Writer
	issuer *auth.Local
}

func (d *demoRun) call(ctx context.Context, person, method, path string, body any) (int, []byte, error) {
	token, err := d.issuer.Issue(auth.Identity{Organisation: demoTenant, Subject: person})
	if err != nil {
		return 0, nil, err
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, d.api+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := http.DefaultClient.Do(req) // #nosec G704 -- the operator gives the address
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	return res.StatusCode, out, err
}

func (d *demoRun) ask(ctx context.Context, person, question string) (a demoAnswer, err error) {
	status, body, err := d.call(ctx, person, http.MethodPost, "/api/v1/questions", map[string]string{"question": question})
	if err != nil {
		return a, err
	}
	if status != http.StatusOK {
		return a, fmt.Errorf("the API answered with status %d", status)
	}
	return a, json.Unmarshal(body, &a)
}

// show asks until the answer is as expected, because documents take a few seconds to be indexed.
func (d *demoRun) show(ctx context.Context, person, question, status, want string) error {
	limit := time.Now().Add(90 * time.Second)
	for {
		a, err := d.ask(ctx, person, question)
		if err != nil {
			return err
		}
		if a.Status == status && strings.Contains(a.Answer, want) {
			_, _ = fmt.Fprintf(d.out, "  %s asks: %s\n  Answer (%s): %s\n", person, question, a.Status, a.Answer)
			for _, c := range a.Citations {
				_, _ = fmt.Fprintf(d.out, "    [%s] %s, version %d\n", c.Marker, c.Title, c.Version)
			}
			_, _ = fmt.Fprintln(d.out)
			return nil
		}
		if time.Now().After(limit) {
			return fmt.Errorf("%s expected %s with %q, but got %s: %s", person, status, want, a.Status, a.Answer)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// demo shows the main promises of the platform and fails if one of them does not hold.
func demo(ctx context.Context, cfg *config.Config, api string, out io.Writer) (err error) {
	issuer, err := auth.NewLocal(cfg.Env, cfg.Auth.LocalSecret, cfg.Auth.LocalTokenTTL, time.Now)
	if err != nil {
		return err
	}
	if cfg.Ingest.WatchRoot == "" {
		return errors.New("RAG_INGEST__WATCH_ROOT is required")
	}
	stores, err := server.OpenStores(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = stores.Close(context.WithoutCancel(ctx)) }()
	var lawyer string
	if err := stores.DB.InSystem(ctx, func(tx pgx.Tx) error {
		tenant, err := repository.TenantByExternalID(ctx, tx, demoTenant)
		if err != nil {
			return err
		}
		return stores.DB.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT id::text FROM users WHERE subject = 'lawyer'").Scan(&lawyer)
		})
	}); err != nil {
		return fmt.Errorf("the demo company is missing, run seed first: %w", err)
	}
	d := &demoRun{api: api, out: out, issuer: issuer}
	policy := filepath.Join(cfg.Ingest.WatchRoot, demoTenant, "support", "demo-monsoon-surcharge.md")
	contract := filepath.Join(cfg.Ingest.WatchRoot, demoTenant, "contracts", "demo-monsoon-surcharge.md")
	member := "/api/v1/admin/groups/legal/members/" + lawyer
	membership := func(ctx context.Context, method string) error {
		status, _, err := d.call(ctx, "admin", method, member, nil)
		if err == nil && status != http.StatusNoContent {
			err = fmt.Errorf("changing the group failed with status %d", status)
		}
		return err
	}
	defer func() { // Leave everything as it was, so that the demo can run again.
		clean := context.WithoutCancel(ctx)
		err = errors.Join(err, membership(clean, http.MethodPut), os.Remove(policy), os.Remove(contract))
	}()
	if err := errors.Join(
		os.WriteFile(policy, []byte("# Monsoon surcharge policy\n\nThe monsoon surcharge limit is Rs 15 per order.\n"), 0o600),
		os.WriteFile(contract, []byte("# Monsoon surcharge agreement\n\nThe monsoon surcharge limit for partner restaurants is Rs 40 per order under the signed agreement.\n"), 0o600),
	); err != nil {
		return err
	}
	step := func(text string) { _, _ = fmt.Fprintln(out, text) }

	step("1. The same question gets the answer that each person may see.")
	if err := errors.Join(d.show(ctx, "support", demoQuestion, "answered", "Rs 15"), d.show(ctx, "lawyer", demoQuestion, "answered", "Rs 40")); err != nil {
		return err
	}
	step("2. The policy changes from Rs 15 to Rs 25, and so does the answer.")
	if err := os.WriteFile(policy, []byte("# Monsoon surcharge policy\n\nThe monsoon surcharge limit is Rs 25 per order.\n"), 0o600); err != nil {
		return err
	}
	if err := d.show(ctx, "support", demoQuestion, "answered", "Rs 25"); err != nil {
		return err
	}
	step("3. The lawyer leaves the legal group. The very next question finds nothing.")
	if err := membership(ctx, http.MethodDelete); err != nil {
		return err
	}
	a, err := d.ask(ctx, "lawyer", demoQuestion)
	if err != nil {
		return err
	}
	if a.Status != "not_found" || strings.Contains(a.Answer, "Rs") || len(a.Citations) > 0 {
		return fmt.Errorf("the lawyer still got an answer: %s", a.Answer)
	}
	_, _ = fmt.Fprintf(out, "  lawyer asks: %s\n  Answer (%s): %s\n\n", demoQuestion, a.Status, a.Answer)
	step("4. Something that no document answers gets an honest reply.")
	if err := d.show(ctx, "support", "What is the dress code on the moon base?", "not_found", ""); err != nil {
		return err
	}
	step("Everything behaved as promised.")
	return nil
}
