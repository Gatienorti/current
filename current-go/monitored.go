package current

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.laravel.com/web"
)

const monitoredTagLimit = 128

var safeMonitoredTag = regexp.MustCompile(`^[^\x00-\x20\x7f]{1,100}$`)
var credentialTag = regexp.MustCompile(`(?i)(token|password|secret|api[_-]?key)[=:]`)

type monitoredTag struct {
	Tag   string
	Since int64
	Days  int
}

func (d *Dashboard) validMonitoredTag(tag string) bool {
	if len(tag) > 100 || !safeMonitoredTag.MatchString(tag) || credentialTag.MatchString(tag) {
		return false
	}
	return slices.ContainsFunc(d.options.TagPrefixes, func(prefix string) bool {
		return prefix != "" && strings.HasPrefix(tag, prefix)
	})
}

func (d *Dashboard) watchTag(ctx context.Context, tag string, days int) error {
	for range 8 {
		rows, err := d.db.QueryContext(ctx, `SELECT slot, tag FROM monitored_tags`)
		if err != nil {
			return err
		}
		var taken [monitoredTagLimit]bool
		exists := false
		for rows.Next() {
			var slot int
			var name string
			if err := rows.Scan(&slot, &name); err != nil {
				rows.Close()
				return err
			}
			if slot >= 0 && slot < len(taken) {
				taken[slot] = true
			}
			exists = exists || name == tag
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		slot := slices.Index(taken[:], false)
		if slot < 0 {
			return errWatchLimit
		}
		result, err := d.db.ExecContext(ctx, `INSERT OR IGNORE INTO monitored_tags(slot,tag,since,days) VALUES(?,?,?,?)`,
			slot, tag, time.Now().UnixMilli(), days)
		if err != nil {
			return err
		}
		added, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if added == 1 {
			return nil
		}
	}
	return errWatchLimit
}

var errWatchLimit = errors.New("current: monitored tag limit reached or concurrent update")

const monitoredMembership = "EXISTS (SELECT 1 FROM json_each(nullif(a.tags, '')) WHERE value = mt.tag)"

func retainMonitoredAttempt(ctx context.Context, w sqlWriter, id int64) error {
	_, err := w.ExecContext(ctx, `INSERT INTO retained_attempts(observation,tag,expires)
		SELECT a.id, mt.tag, a.observed + mt.days * 86400000
		FROM attempts a CROSS JOIN monitored_tags mt
		WHERE a.id=? AND a.observed>=mt.since AND `+monitoredMembership, id)
	return err
}

func (d *Dashboard) monitoredPage(r *web.Request) *web.Response {
	tag := r.URL.Query().Get("tag")
	data := page{Title: "Monitored tags", MonitorTag: tag, MonitorToken: d.batchControlToken(r)}
	if tag != "" && !d.validMonitoredTag(tag) {
		return notFound()
	}
	rows, err := d.db.QueryContext(r, `SELECT tag,since,days FROM monitored_tags ORDER BY tag`)
	if err != nil {
		return unavailable()
	}
	for rows.Next() {
		var item monitoredTag
		if err := rows.Scan(&item.Tag, &item.Since, &item.Days); err != nil {
			rows.Close()
			return unavailable()
		}
		if d.validMonitoredTag(item.Tag) {
			data.MonitorTags = append(data.MonitorTags, item)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return unavailable()
	}
	if tag != "" {
		stmt := `SELECT ` + attemptListColumns + ` FROM attempts a
			WHERE EXISTS (SELECT 1 FROM retained_attempts rt WHERE rt.observation=a.id AND rt.tag=? AND rt.expires>?)`
		if r.URL.Query().Get("failed") == "1" {
			stmt += " AND a.outcome='failed'"
			data.MonitorFailed = true
		}
		rows, err := d.db.QueryContext(r, stmt+` ORDER BY a.id DESC LIMIT 100`, tag, time.Now().UnixMilli())
		if err != nil {
			return unavailable()
		}
		data.Attempts, err = scanAttempts(rows)
		if err != nil {
			return unavailable()
		}
	}
	return d.render("monitored", data)
}

func (d *Dashboard) monitoredControl(r *web.Request) *web.Response {
	var form struct {
		Token  string `json:"_token"`
		Action string `json:"action"`
		Tag    string `json:"tag"`
		Days   int    `json:"days"`
	}
	token := d.batchControlToken(r)
	if token == "" || r.BindInto(&form) != nil || subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	if !d.validMonitoredTag(form.Tag) {
		return web.Text("Enter an approved tag without spaces or credentials.").WithStatus(http.StatusUnprocessableEntity)
	}
	var err error
	switch form.Action {
	case "watch":
		if form.Days < 7 || form.Days > 30 {
			return web.Text("Choose a retention period from 7 to 30 days.").WithStatus(http.StatusUnprocessableEntity)
		}
		err = d.watchTag(r, form.Tag, form.Days)
	case "unwatch":
		_, err = d.db.ExecContext(r, `DELETE FROM monitored_tags WHERE tag=?`, form.Tag)
	default:
		return web.Text("Unsupported action.").WithStatus(http.StatusBadRequest)
	}
	if errors.Is(err, errWatchLimit) {
		return web.Text("Monitored tags are full or being edited.").WithStatus(http.StatusConflict)
	}
	if err != nil {
		return unavailable()
	}
	return web.Redirect("/current/monitoring/tags").WithStatus(http.StatusSeeOther)
}
