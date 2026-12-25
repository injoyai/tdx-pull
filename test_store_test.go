package pull

import (
	"github.com/injoyai/tdx-pull/internal/testutil"
	"github.com/injoyai/tdx-pull/model"
)

type memoryStore = testutil.Store

func testStore(name string) *memoryStore { return testutil.NewStore(name) }

func hasMinutes(s *Service, c model.Code, y int) bool {
	at, err := s.Bars().LastMinuteTime(c, y)
	return err == nil && at != ""
}
