package httpx

// HoldDisk simulates a running copy of size bytes (negative gives them back).
func (s *Server) HoldDisk(size int64) { s.disk.Release(-size) }
