package game

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ggmolly/belfast/internal/connection"
	"github.com/ggmolly/belfast/internal/db"
	"github.com/ggmolly/belfast/internal/protobuf"
)

func regressionCommander(t *testing.T) (*db.Store, uint32) {
	t.Helper()
	store, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.CreateCommander(t.Context(), db.CreateCommanderParams{AccountID: 1, Name: "Test"})
	if err != nil {
		t.Fatal(err)
	}
	return store, row.ID
}

func TestChapterLoopAndFullClear(t *testing.T) {
	ctx := t.Context()
	store, commanderID := regressionCommander(t)
	client := &connection.Client{CommanderID: commanderID}
	game := &Game{DB: store}
	const chapterID = 1
	template := &chapterTemplate{
		id: chapterID, progressBoss: 100, fullClearStar: true,
		grids:         []chapterGrid{{row: 1, column: 1, walkable: true, kind: gridBorn}, {row: 1, column: 2, walkable: true}},
		isAmbush:      true,
		ambushes:      []uint32{1},
		ambushRatios:  []ambushRatio{{row: 1, column: 2, ratio: 10000}},
		winConditions: []chapterWinCondition{{kind: 1, param: 1}},
	}
	previous := chapterTemplates
	chapterTemplates = map[uint32]*chapterTemplate{chapterID: template}
	t.Cleanup(func() { chapterTemplates = previous })
	req := &protobuf.CS_13101{
		Id: proto.Uint32(chapterID), LoopFlag: proto.Uint32(1),
		Fleet: &protobuf.FLEET_INFO{MainTeam: []*protobuf.TEAM_INFO{{Id: proto.Uint32(1)}}},
	}
	start := func(loopFlag uint32) *chapterSession {
		t.Helper()
		req.LoopFlag = proto.Uint32(loopFlag)
		if err := game.handleTracking13101(client, req); err != nil {
			t.Fatal(err)
		}
		session, err := loadChapter(ctx, store.Queries, commanderID)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	if session := start(1); session != nil {
		t.Fatal("loop sortie was accepted before the chapter was cleared")
	}
	normal := start(0)
	if normal == nil || normal.info.GetLoopFlag() != 0 || normal.springAmbush(1, 2) == nil {
		t.Fatal("normal sortie did not produce the configured ambush")
	}
	checkClear := func(session *chapterSession, enemyFlag, wantCount uint32) {
		t.Helper()
		setCell(session.cell(1, 1), attachBoss, 1, cellFlagDisabled)
		setCell(session.cell(1, 2), attachEnemy, 1, enemyFlag)
		if err := game.retreat(ctx, client, session, 0, false); err != nil {
			t.Fatal(err)
		}
		state, err := chapterList(ctx, store.Queries, commanderID, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows := state.GetChapterList()
		if len(rows) != 1 || rows[0].GetTakeBoxCount() != wantCount {
			t.Fatalf("chapter list after retreat = %v, want full-clear count %d", rows, wantCount)
		}
	}
	checkClear(normal, cellFlagActive, 0)
	loop := start(1)
	if loop == nil || loop.info.GetLoopFlag() != 1 || loop.springAmbush(1, 2) != nil {
		t.Fatal("loop flag was lost or a loop sortie produced an ambush")
	}
	checkClear(loop, cellFlagDisabled, 1)
	checkClear(start(0), cellFlagActive, 1)
}

func TestChapterFullClearEnemyTypes(t *testing.T) {
	oldBoxes := chapterBoxes
	chapterBoxes = map[uint32]boxTemplate{1: {Type: chapterBoxEnemy}, 2: {Type: 1}}
	t.Cleanup(func() { chapterBoxes = oldBoxes })
	cell, champion := &protobuf.CHAPTERCELLINFO_P13{}, &protobuf.CHAPTERCELLINFO_P13{}
	session := &chapterSession{info: &protobuf.CURRENTCHAPTERINFO{
		CellList: []*protobuf.CHAPTERCELLINFO_P13{cell},
		AiList:   []*protobuf.CHAPTERCELLINFO_P13{champion},
	}}
	setCell(champion, attachEnemy, 1, cellFlagDisabled)
	for _, tc := range []struct {
		name   string
		kind   uint32
		id     uint32
		blocks bool
	}{
		{"enemy", attachEnemy, 1, true},
		{"elite", attachElite, 1, true},
		{"enemy box", attachBox, 1, true},
		{"supply box", attachBox, 2, false},
		{"ambush", attachAmbush, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCell(cell, tc.kind, tc.id, cellFlagActive)
			if session.allEnemiesDefeated() == tc.blocks {
				t.Fatalf("active cell of type %d, want blocks = %t", tc.kind, tc.blocks)
			}
			setCell(cell, tc.kind, tc.id, cellFlagDisabled)
			if !session.allEnemiesDefeated() {
				t.Fatal("a disabled cell blocked a full clear")
			}
		})
	}
	setCell(champion, attachEnemy, 1, cellFlagActive)
	if session.allEnemiesDefeated() {
		t.Fatal("an active champion did not block a full clear")
	}
}

func TestAddShipLocksFirstAcquisition(t *testing.T) {
	ctx := t.Context()
	store, commanderID := regressionCommander(t)
	const first, variant, withoutFlag, legacy = 10, 20, 30, 40
	oldShips, oldSkins, oldGroups := ownableShips, shipSkins, archiveGroups
	ownableShips = map[uint32]shipTemplate{
		first: {GroupType: 1}, variant: {GroupType: 1}, withoutFlag: {GroupType: 3}, legacy: {GroupType: 4},
	}
	shipSkins = map[uint32]shipSkin{0: {}}
	archiveGroups = map[uint32]bool{1: true, 3: true, 4: true}
	t.Cleanup(func() { ownableShips, shipSkins, archiveGroups = oldShips, oldSkins, oldGroups })

	add := func(templateID uint32, wantLocked bool) uint32 {
		t.Helper()
		var info *protobuf.SHIPINFO
		if err := store.InTx(ctx, func(queries *db.Queries) error {
			var err error
			info, err = newTx(ctx, queries, commanderID).AddShip(templateID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		id := info.GetId()
		row, err := store.GetShip(ctx, db.GetShipParams{CommanderID: commanderID, ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if (info.GetIsLocked() != 0) != wantLocked || row.IsLocked != wantLocked {
			t.Fatalf("ship %d lock in reply = %d, stored lock = %t, want %t", templateID, info.GetIsLocked(), row.IsLocked, wantLocked)
		}
		return id
	}
	add(withoutFlag, false)
	if err := store.AddCommonFlag(ctx, db.AddCommonFlagParams{CommanderID: commanderID, FlagID: lockNewShipFlag}); err != nil {
		t.Fatal(err)
	}
	id := add(first, true)
	if err := store.DeleteShip(ctx, db.DeleteShipParams{CommanderID: commanderID, ID: id}); err != nil {
		t.Fatal(err)
	}
	add(variant, false)
	if _, err := store.CreateShip(ctx, NewShip(commanderID, legacy)); err != nil {
		t.Fatal(err)
	}
	add(legacy, false)
}
