package preview

// diskEvictionHeap orders files by capture time, breaking ties by basename.
type diskEvictionHeap []*diskThumbEntry

func (h diskEvictionHeap) Len() int { return len(h) }
func (h diskEvictionHeap) Less(i, j int) bool {
	a, b := h[i], h[j]
	if a.modTime.Equal(b.modTime) {
		return a.name < b.name
	}
	return a.modTime.Before(b.modTime)
}
func (h diskEvictionHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *diskEvictionHeap) Push(x any) {
	e := x.(*diskThumbEntry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *diskEvictionHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	return e
}
