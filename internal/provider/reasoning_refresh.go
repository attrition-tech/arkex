package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/attrition-tech/arkex/internal/config"
	"github.com/gofrs/flock"
)

// reasoningFingerprint invalidates discovery when request settings change,
// without coupling it to learned context limits, names, or session effort.
// Credentials are hashed, never persisted in the discovery metadata.
func reasoningFingerprint(ref config.ModelRef) string {
	c := ref.Conn
	c.Models, c.Name = nil, ""
	b, _ := json.Marshal(struct {
		Connection config.Connection
		Model      string
		Compat     config.Compat
		Levels     []string
		Default    string
	}{c, ref.Model.ID, ref.Model.Compat, ref.Model.ReasoningLevels, ref.Model.ReasoningDefault})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// ReasoningRefreshDue reports whether this enabled Chat Completions model
// needs discovery. Subscription capabilities come from their own catalog.
func ReasoningRefreshDue(ref config.ModelRef) bool {
	return !ref.Conn.Disabled && !ref.Model.Disabled && ref.Conn.Kind != config.KindSubscription &&
		(ref.Conn.API == "" || ref.Conn.API == config.APIOpenAICompat) &&
		(ref.Model.ReasoningRefreshAfter <= time.Now().Unix() || ref.Model.ReasoningFingerprint != reasoningFingerprint(ref))
}

// RefreshReasoning discovers and saves controls for every enabled model on a
// connection, or just modelID when nonempty (a noninteractive request). Checks
// are sequential, cached for 24 hours, and retried after 15 minutes on failure.
// A per-connection lock prevents duplicate probes across Arkex processes; it
// never holds the config writer lock during network calls. Another owner is
// left to finish rather than delaying a new session.
//
// updated receives durable results, including cached ones, on this goroutine.
// Consumers must apply them at an idle boundary, not to an in-flight request.
func RefreshReasoning(ctx context.Context, path, connectionID, modelID string, updated func(config.ModelRef, config.Model)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, err := config.Read(path)
	if err != nil || cfg == nil {
		return err
	}
	conn := cfg.Connections[connectionID]
	if conn.Disabled || conn.Kind == config.KindSubscription || (conn.API != "" && conn.API != config.APIOpenAICompat) {
		return nil
	}
	lock := flock.New(fmt.Sprintf("%s.reasoning-%x.lock", path, sha256.Sum256([]byte(connectionID))), flock.SetPermissions(0o600))
	defer func() { _ = lock.Close() }()
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return err
	}
	// Re-read after taking ownership: another process may have just finished.
	cfg, err = config.Read(path)
	if err != nil || cfg == nil {
		return err
	}
	conn = cfg.Connections[connectionID]
	var failures, connectionFailure error
	for _, md := range conn.EnabledModels() {
		if modelID != "" && md.ID != modelID {
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		// Honor edits made by another process before sending the next model's
		// probes. The compare-and-save below also guards edits during a probe.
		latest, err := config.Read(path)
		if err != nil {
			return errors.Join(failures, err)
		}
		if latest == nil || reasoningFingerprint(config.ModelRef{Conn: latest.Connections[connectionID]}) != reasoningFingerprint(config.ModelRef{Conn: conn}) {
			return errors.Join(failures, errors.New("connection changed during reasoning discovery"))
		}
		models := latest.Connections[connectionID].Models
		i := slices.IndexFunc(models, func(current config.Model) bool { return current.ID == md.ID })
		if i < 0 || models[i].Disabled {
			continue
		}
		md = models[i]
		ref := config.ModelRef{ConnID: connectionID, Conn: conn, Model: md}
		if ReasoningRefreshDue(ref) {
			result, checkErr := CheckedReasoning{}, connectionFailure
			if checkErr == nil {
				result, checkErr = CheckReasoning(ctx, ref, nil)
			}
			// Quitting is not a provider failure and must not poison the cache.
			if ctx.Err() != nil {
				return errors.Join(failures, ctx.Err())
			}
			delay := 24 * time.Hour
			if checkErr != nil {
				delay = 15 * time.Minute
				failures = errors.Join(failures, fmt.Errorf("%s: %w", ref.String(), checkErr))
				var httpErr reasoningHTTPError
				if errors.As(checkErr, &httpErr) && (httpErr == 401 || httpErr == 403 || httpErr == 429 || httpErr >= 500) {
					connectionFailure = checkErr // do not hammer a failing server for every model
				}
			} else {
				md.ReasoningLevels, md.ReasoningChecked = result.Levels, true
				if ref.Compat().Thinking != result.Protocol || !slices.Contains(result.Levels, md.ReasoningDefault) {
					md.ReasoningDefault = "" // validation cannot discover the server's default
				}
				md.Compat.Thinking = result.Protocol
			}
			md.ReasoningRefreshAfter = time.Now().Add(delay).Unix()
			next := ref
			next.Model = md
			md.ReasoningFingerprint = reasoningFingerprint(next)
			if err := config.SaveReasoning(path, ref, md); err != nil {
				// An edit/deletion invalidates this snapshot, including remaining models.
				return errors.Join(failures, err)
			}
		}
		if updated != nil {
			updated(ref, md)
		}
	}
	return failures
}
