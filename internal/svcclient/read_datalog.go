package svcclient

// Read API client for the datalog reads (readstore, GET /read/...): one method per readstore method,
// using c.c.get with c.c.short (c.c.long for big answers such as tracks and data logs).
