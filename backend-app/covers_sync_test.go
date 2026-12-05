package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

type coversTestTransport func(*http.Request) (*http.Response, error)

func (f coversTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFetchCoversDataChampionshipWeekend(t *testing.T) {
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: t.TempDir()})
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	oldApp, oldClient := pocketbaseApp, schedulerHTTPClient
	oldCounts := getSchedulerCounts("get-covers-data")
	t.Cleanup(func() {
		pocketbaseApp, schedulerHTTPClient = oldApp, oldClient
		setSchedulerCounts("get-covers-data", oldCounts)
		_ = app.ResetBootstrapState()
	})
	pocketbaseApp = app

	collection := func(name string, fields ...core.Field) *core.Collection {
		t.Helper()
		c := core.NewBaseCollection(name)
		c.Fields.Add(fields...)
		if err := app.Save(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	save := func(c *core.Collection, values map[string]any) *core.Record {
		t.Helper()
		r := core.NewRecord(c)
		for name, value := range values {
			r.Set(name, value)
		}
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	relation := func(name string, c *core.Collection) core.Field {
		return &core.RelationField{Name: name, CollectionId: c.Id, MaxSelect: 1}
	}
	leagues := collection("leagues", &core.TextField{Name: "status"})
	seasons := collection("seasons", relation("league", leagues), &core.TextField{Name: "status"})
	weeks := collection("weeks", relation("season", seasons), &core.NumberField{Name: "number"},
		&core.DateField{Name: "start_date"}, &core.DateField{Name: "end_date"})
	collection("teams", &core.TextField{Name: "display_name"}, &core.TextField{Name: "league"})
	games := collection("games", &core.TextField{Name: "game_id"}, &core.DateField{Name: "date"},
		&core.TextField{Name: "status"}, &core.TextField{Name: "home_name"},
		&core.NumberField{Name: "home_score"}, &core.NumberField{Name: "away_score"},
		&core.NumberField{Name: "home_spread"}, &core.NumberField{Name: "provider_week"},
		&core.NumberField{Name: "week"})
	collection("league_games", relation("league", leagues), relation("game", games), relation("week", weeks),
		&core.BoolField{Name: "included"}, &core.BoolField{Name: "manual_override"})
	league := save(leagues, map[string]any{"status": "ACTIVE"})
	season := save(seasons, map[string]any{"league": league.Id, "status": "ACTIVE"})
	week := save(weeks, map[string]any{"season": season.Id, "number": 14,
		"start_date": "2026-12-04T06:00:00Z", "end_date": "2026-12-07T06:00:00Z"})

	// These are the matchup IDs and kickoff times Covers returned on Dec 5, 2026.
	slate := map[string]string{
		"379288": "2026-12-05T01:00:00Z", "379289": "2026-12-05T17:00:00Z",
		"379290": "2026-12-05T17:00:00Z", "379291": "2026-12-06T01:00:00Z",
		"379292": "2026-12-05T21:00:00Z", "396356": "2026-12-05T01:00:00Z",
		"396363": "2026-12-04T23:00:00Z", "396521": "2026-12-05T00:00:00Z",
		"396522": "2026-12-06T01:00:00Z", "396554": "2026-12-05T02:00:00Z",
	}
	finalStatus, homeScore := "Scheduled", 0
	schedulerHTTPClient = &http.Client{Transport: coversTestTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/sports/nfl/matchups":
			body = `<article id="nfl-123"></article>`
		case "/sports/ncaaf/matchups":
			for id := range slate {
				body += fmt.Sprintf(`<article id="ncaaf-%s"></article>`, id)
			}
		case "/sport/matchupodds/linehistoryjson":
			id := req.URL.Query().Get("gameId")
			kickoff, sport, phase, status, score := slate[id], "NCAAF", "ConferenceChampionship", finalStatus, homeScore
			if id == "123" {
				kickoff, sport, phase, status, score = "2026-12-06T18:00:00Z", "NFL", "Week 13", "Scheduled", 0
				if finalStatus == "Complete" {
					phase = "" // A missing provider phase must not erase the previously saved week.
				}
			}
			body = fmt.Sprintf(`{"game":{"gameId":%s,"startDate":%q,"leagueName":%q,"seasonPhase":%q,"status":%q,"homeTeamScore":%d,"homeTeam":{"displayName":"Home"},"awayTeam":{"displayName":"Away"}},"odds":[{"sportsbookName":"bet365","spreadHistory":[{"spread":-3.5,"oddsDate":"2026-12-03T12:00:00Z"}]}]}`, id, kickoff, sport, phase, status, score)
			if kickoff == "" {
				return nil, fmt.Errorf("unexpected Covers game %s", id)
			}
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	FetchCoversData()
	if got := getSchedulerCounts("get-covers-data"); got.Created != len(slate)+1 || got.Failed != 0 {
		t.Fatalf("first sync counts: %+v", got)
	}

	// Re-sync the same slate with updated scores, and verify records are reused.
	finalStatus, homeScore = "Complete", 34
	FetchCoversData()
	if got := getSchedulerCounts("get-covers-data"); got.Updated != len(slate)+1 || got.Failed != 0 {
		t.Fatalf("second sync counts: %+v", got)
	}

	for providerID, kickoff := range slate {
		game, err := GetGameData(providerID)
		if err != nil || game == nil || game.Week != 0 || game.HomeScore != 34 || game.HomeSpread != -3.5 ||
			game.HomeName != "Home" || game.Status != "COMPLETE" || !strings.HasPrefix(game.Date, strings.ReplaceAll(kickoff[:19], "T", " ")) {
			t.Fatalf("unexpected imported game %s: %+v (err: %v)", providerID, game, err)
		}
		assignment, err := app.FindFirstRecordByData("league_games", "game", game.ID)
		if err != nil || assignment.GetString("week") != week.Id || !assignment.GetBool("included") {
			t.Fatalf("game %s not assigned to the date window: %v", providerID, err)
		}
	}
	if game, err := GetGameData("123"); err != nil || game == nil || game.Week != 13 {
		t.Fatalf("regular-season provider week not preserved: %+v, %v", game, err)
	}
}
