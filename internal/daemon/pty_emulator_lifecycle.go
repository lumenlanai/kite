package daemon

import "io"

// Close the response pipe and join its reader before closing the emulator.
// vt.Emulator.Read/Close share an unsynchronised closed flag; closing its
// thread-safe pipe first avoids racing that flag. Screen snapshots stay readable.
func (s *ptySession) closeEmulator() {
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	if s.emu == nil {
		return
	}
	if s.emuDrainDone != nil {
		// The pinned vt implementation exposes its io.PipeWriter through InputPipe.
		if closer, ok := s.emu.InputPipe().(io.Closer); ok {
			_ = closer.Close()
		}
		<-s.emuDrainDone
	}
	_ = s.emu.Close()
}

// Rejected starts never enter Run, so the spawning caller owns all cleanup.
// Do not emit session.done: the caller reports the failed start itself.
func abortUnstartedTermSession(sess termSession) {
	forceKillSession(sess)
	if ps, ok := sess.(*ptySession); ok {
		_ = ps.backend().Wait()
		ps.closeEmulator()
	}
}
