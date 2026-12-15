package engine

import (
	"context"
	"testing"
)

func testDemoRequestTotal(t *testing.T, s *Store) int64 {
	t.Helper()
	stats, err := s.AdminStats(context.Background())
	if err != nil {
		t.Fatalf("admin stats unavailable while checking demo total: %v", err)
	}
	return stats.DemoRequestsTotal
}
