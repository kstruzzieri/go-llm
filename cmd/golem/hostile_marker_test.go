package main

// hostileMarker is planted in every text a server, model, subprocess or
// database chose, so a pin can show whether a surface carries it (#917).
const hostileMarker = "SECRET-MARKER-917"

// hostileEscape is a terminal escape sequence for the same purpose, where a
// field can hold one.
const hostileEscape = "\x1b[31m"
