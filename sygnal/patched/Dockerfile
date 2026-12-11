ARG SYGNAL_TAG
FROM matrixdotorg/sygnal:${SYGNAL_TAG}
# Sygnal drops badge-only pushes whose unread count is 0 (truthiness check), so clients are never
# told that everything was read on another device. Forward a zero count like any other value.
RUN f="$(python -c 'import os, sygnal; print(os.path.join(os.path.dirname(sygnal.__file__), "gcmpushkin.py"))')" \
 && test "$(grep -c '                if n.counts.unread:' "$f")" -eq 2 \
 && test "$(grep -c '                if n.counts.missed_calls:' "$f")" -eq 2 \
 && sed -i -e 's/^                if n.counts.unread:$/                if n.counts.unread is not None:/' \
           -e 's/^                if n.counts.missed_calls:$/                if n.counts.missed_calls is not None:/' "$f" \
 && test "$(grep -c 'if n.counts.unread is not None:' "$f")" -eq 2 \
 && python -m compileall -q "$f"
