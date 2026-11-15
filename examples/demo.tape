# Run from the repository root with: task record-demo
# Uses ntrecord (VHS-compatible .tape runner with native Kitty graphics support).
Output dist/demo.gif
Output dist/demo.txt

Set Shell /bin/sh
Env ENV ""
Env PS1 "demo> "
Env COLORTERM "truecolor"
Env CLICOLOR_FORCE "1"
Set FontFamily "Go Mono"
Set FontSize 16
Set Columns 124
Set Rows 35
Set Theme "Catppuccin Mocha"
Set Padding 16
Set Margin 10
Set MarginFill "#0b0f17"
Set WindowBar Colorful
Set BorderRadius 10
Set Framerate 10
Set TypingSpeed 60ms
Set WaitTimeout 15s

# 1. Launch Multi-Surface Layout & 3D App Studio (ntlayout term + px -> 3D Ops Wall).
Hide
Type@1ms "./bin/m9-browser --preset layout-apps --gpu-backend software"
Enter
Wait+Screen /NEBULA STUDIO/
Sleep 900ms
Type "D"
Sleep 200ms
Type "0"
Sleep 900ms
Show

Screenshot dist/demo.png
Sleep 1.6s
Type "D"
Sleep 1.3s
Type "F"
Sleep 800ms
Type "F"
Sleep 1.4s
Type "F"
Sleep 800ms

# 2. Switch to Composable Subgraphs & PTS Subtitle Cinema Stage (graph/* + tuiffects).
Hide
Type "q"
Sleep 700ms
Ctrl+U
Sleep 100ms
Type@1ms "./bin/m9-browser --preset subgraphs --gpu-backend software"
Enter
Wait+Screen /NEBULA STUDIO/
Sleep 900ms
Type "0"
Sleep 900ms
Show

Sleep 1.8s
Type "O"
Sleep 1.5s

# 3. Switch to 3D Diorama Studio (plasma compute -> nt3d -> bloom + inline params & Grid toggle).
Hide
Type "q"
Sleep 700ms
Ctrl+U
Sleep 100ms
Type@1ms "./bin/m9-browser --preset gpu-3d --gpu-backend software"
Enter
Wait+Screen /NEBULA STUDIO/
Sleep 900ms
Type "0"
Sleep 900ms
Show

Sleep 1.5s
Type "W"
Sleep 1.2s
Type "v"
Sleep 1.0s

Hide
Type "q"
Sleep 300ms
