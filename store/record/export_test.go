package record

// SetBeforeUndoRead installs f as v's chain-step hook: [Visibility.Resolve]
// calls it with the step's target after it resolved the version's stamp and
// before it reads the undo record. A nil f removes it. Test-only seam (task
// 3560).
func SetBeforeUndoRead(v *Visibility, f func(Target)) {
	if f == nil {
		v.beforeUndoRead.Store(nil)
		return
	}
	v.beforeUndoRead.Store(&f)
}
