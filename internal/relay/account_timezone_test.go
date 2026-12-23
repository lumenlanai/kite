package relay

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/wire"
)

// Preview and save must describe the same change, on both stores.
func TestTimezonePreviewMatchesSave(t *testing.T) {
	type affected struct {
		ID, Name string
		NextAt   *string
	}
	type view struct {
		Tz, Source    string
		Set           bool
		Affected      []affected
		AffectedTotal int
		Rescheduled   int
		Expired       int
	}
	for _, store := range []string{"memory", "mysql"} {
		t.Run(store, func(t *testing.T) {
			a, api, _, _ := botTestApp(t, "2026-12-14T16:00:00Z")
			if store == "mysql" {
				pg := groupTestMySQL(t)
				for _, table := range []string{"kite_bots", "kite_bot_runs", "kite_bot_months", "kite_account_timezones"} {
					_, err := pg.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "TRUNCATE TABLE "+table)
					mcpCheck.NoError(t, err)
				}
				a.bots = newBotStore(pg)
			}
			web := fakeWebConn(groupTestOwner, false)
			web.userWeb, web.botsCap = true, true
			a.hub.addWeb(web)
			changedBots := func() []string {
				t.Helper()
				var ids []string
				for _, frame := range collectDaemonFrames(web) {
					if frame.Type != wire.TypeBotEvent {
						continue
					}
					var event wire.BotEvent
					mcpCheck.NoError(t, frame.Decode(&event))
					mcpCheck.Equal(t, "bot.changed", event.Kind)
					ids = append(ids, event.BotID)
				}
				slices.Sort(ids)
				return ids
			}
			get := func(path string) (out view) {
				t.Helper()
				api.json(http.MethodGet, path, nil, &out)
				return out
			}
			options := func() (out struct {
				Timezone    string
				TimezoneSet bool
			}) {
				t.Helper()
				api.json(http.MethodGet, "/v1/bots/options", nil, &out)
				return out
			}
			bot := func(id string) (out wire.BotView) {
				t.Helper()
				api.json(http.MethodGet, "/v1/bots/"+id, nil, &out)
				return out
			}

			// A server fallback zone does not count as one the user set.
			unset := get("/v1/account/timezone")
			mcpCheck.False(t, unset.Set)
			mcpCheck.Equal(t, "", unset.Source)
			mcpCheck.True(t, unset.Affected == nil)
			mcpCheck.False(t, options().TimezoneSet)

			// A server zone called "Local" is named after the localtime link, or left empty.
			link := filepath.Join(t.TempDir(), "localtime")
			mcpCheck.NoError(t, os.Symlink("../usr/share/zoneinfo/Asia/Shanghai", link))
			plain := filepath.Join(t.TempDir(), "localtime")
			mcpCheck.NoError(t, os.WriteFile(plain, []byte("TZif"), 0o600))
			a.localZone = time.FixedZone("Local", 0)
			for path, name := range map[string]string{link: "Asia/Shanghai", plain: ""} {
				a.localtimePath = path
				fallback := get("/v1/account/timezone")
				mcpCheck.Equal(t, name, fallback.Tz)
				mcpCheck.False(t, fallback.Set)
				mcpCheck.Equal(t, name, options().Timezone)
			}
			a.localZone = nil

			// A browser suggestion is silent: it may be recorded only when no automation moves.
			var quiet view
			response := api.request("userB", http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Kathmandu", "source": "browser"})
			mcpCheck.Equal(t, http.StatusOK, response.Code)
			mcpCheck.NoError(t, json.Unmarshal(api.request("userB", http.MethodGet, "/v1/account/timezone", nil).Body.Bytes(), &quiet))
			mcpCheck.True(t, quiet.Set)
			mcpCheck.Equal(t, "Asia/Kathmandu", quiet.Tz)

			daily := botTestCreate(t, api, "before any zone", wire.BotTrigger{Kind: "daily", Time: "09:00"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
			daily = bot(daily.BotID)
			changedBots()
			var held view
			api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Kathmandu", "source": "browser"}, &held)
			mcpCheck.Equal(t, "", held.Tz)
			mcpCheck.Equal(t, 0, held.Rescheduled)
			mcpCheck.Equal(t, 0, held.Expired)
			mcpCheck.False(t, get("/v1/account/timezone").Set)
			mcpCheck.Equal(t, daily.Rev, bot(daily.BotID).Rev)
			mcpCheck.True(t, daily.NextAt.Equal(*bot(daily.BotID).NextAt))
			mcpCheck.Equal(t, 0, len(changedBots()))
			var chosen view
			api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Kathmandu", "source": "user"}, &chosen)
			mcpCheck.Equal(t, 1, chosen.Rescheduled)
			mcpCheck.True(t, slices.Equal([]string{daily.BotID}, changedBots()))
			api.json(http.MethodPost, "/v1/bots/"+daily.BotID+"/pause", nil, nil)

			api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "America/Los_Angeles"}, nil)
			mcpCheck.True(t, options().TimezoneSet)
			create := func(name string, trigger wire.BotTrigger) wire.BotView {
				return botTestCreate(t, api, name, trigger, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
			}
			late := create("eleven", wire.BotTrigger{Kind: "daily", Time: "11:00"})
			early := create("nine", wire.BotTrigger{Kind: "daily", Time: "09:00"})
			middle := create("ten", wire.BotTrigger{Kind: "daily", Time: "10:00"})
			once := create("once", wire.BotTrigger{Kind: "once", At: "2026-12-14T12:00"})
			paused := create("paused", wire.BotTrigger{Kind: "daily", Time: "09:00"})
			api.json(http.MethodPost, "/v1/bots/"+paused.BotID+"/pause", nil, nil)
			// Every full hour is the same instant in both zones, so it is not a change.
			hourly := create("hourly", wire.BotTrigger{Kind: "interval", EveryMinutes: 60})
			other := seedOwnedMachine(a, "userB", "m-other", "")
			other.botRunCap = true
			machine, _ := a.registry.Get("m-bot")
			a.registry.ApplyReportedAgents("m-other", machine.Agents, MachineScope{})
			response = api.request("userB", http.MethodPost, "/v1/bots", botArguments{BotView: wire.BotView{
				Name: "not mine", Brief: "Summarize recent work", MachineID: "m-other", Agent: "claude", Workdir: "/work",
				Triggers: []wire.BotTrigger{{Kind: "daily", Time: "09:00"}}, Deliver: wire.BotDelivery{Notify: true},
			}})
			mcpCheck.Equal(t, http.StatusOK, response.Code)

			before := bot(early.BotID)
			changedBots()
			preview := get("/v1/account/timezone?preview=Asia/Tokyo")
			mcpCheck.Equal(t, "America/Los_Angeles", preview.Tz)
			mcpCheck.Equal(t, 4, preview.AffectedTotal)
			// Tokyo is already past the one-time run, so it leads; the rest follow by next run.
			want := []struct{ id, next string }{{once.BotID, ""}, {early.BotID, "2026-12-15T00:00:00Z"}, {middle.BotID, "2026-12-15T01:00:00Z"}}
			mcpCheck.Equal(t, len(want), len(preview.Affected))
			for i, item := range preview.Affected {
				next := ""
				if item.NextAt != nil {
					next = *item.NextAt
				}
				mcpCheck.Equal(t, want[i].id, item.ID)
				mcpCheck.Equal(t, want[i].next, next)
			}
			var tool view
			api.toolOK("kite_set_timezone", map[string]any{"tz": "Asia/Tokyo", "preview": true}, &tool)
			previewJSON, err := json.Marshal(preview)
			mcpCheck.NoError(t, err)
			toolJSON, err := json.Marshal(tool)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, string(previewJSON), string(toolJSON))
			// Previewing writes nothing and announces nothing.
			mcpCheck.Equal(t, before.Rev, bot(early.BotID).Rev)
			mcpCheck.Equal(t, "America/Los_Angeles", get("/v1/account/timezone").Tz)
			mcpCheck.Equal(t, 0, len(changedBots()))

			var saved view
			api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Tokyo"}, &saved)
			mcpCheck.Equal(t, 3, saved.Rescheduled)
			mcpCheck.Equal(t, 1, saved.Expired)
			ids := []string{once.BotID, early.BotID, middle.BotID, late.BotID}
			slices.Sort(ids)
			mcpCheck.True(t, slices.Equal(ids, changedBots()))
			mcpCheck.True(t, bot(once.BotID).NextAt == nil)
			mcpCheck.Equal(t, hourly.Rev, bot(hourly.BotID).Rev)
			for i, id := range []string{early.BotID, middle.BotID, late.BotID} {
				next := bot(id).NextAt
				mcpCheck.True(t, next != nil && next.Equal(time.Date(2026, 12, 15, i, 0, 0, 0, time.UTC)))
			}

			rev := bot(early.BotID).Rev
			var again view
			api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Tokyo"}, &again)
			mcpCheck.Equal(t, 0, again.Rescheduled)
			mcpCheck.Equal(t, 0, again.Expired)
			mcpCheck.Equal(t, rev, bot(early.BotID).Rev)
			mcpCheck.Equal(t, 0, len(changedBots()))
			same := get("/v1/account/timezone?preview=Asia/Tokyo")
			mcpCheck.Equal(t, 0, same.AffectedTotal)
			mcpCheck.True(t, same.Affected != nil && len(same.Affected) == 0)

			bad := api.request(groupTestOwner, http.MethodGet, "/v1/account/timezone?preview=Mars/Base", nil)
			mcpCheck.Equal(t, http.StatusBadRequest, bad.Code)
			mcpCheck.Contains(t, bad.Body.String(), `"field":"tz"`)
		})
	}
}
