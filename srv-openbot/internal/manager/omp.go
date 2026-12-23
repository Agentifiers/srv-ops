package manager

import (
	"context"
	"time"
)

const (
	// OMPDir holds the omp binary in a VM as omp-<sha256>; OMPPath links to it.
	OMPDir  = "/usr/local/lib/srv-openbot"
	OMPPath = "/usr/local/bin/omp"

	ompTimeout = 5 * time.Minute

	// ompScript URL SHA256 installs omp. The binary appears under its final
	// name only once its checksum is verified. An older one stays while a
	// process runs it.
	ompScript = guestPreamble + `lib=` + OMPDir + ` link=` + OMPPath + `
mkdir -p "$lib" "$(dirname "$link")"
new=$lib/omp-$2
if [ ! -x "$new" ]; then
	tmp=$(mktemp "$lib/.omp.XXXXXX")
	trap 'rm -f "$tmp"' EXIT
	curl -fsSL --retry 3 --connect-timeout 20 -o "$tmp" -- "$1" 9>&-
	sum=$(sha256sum "$tmp")
	[ "${sum%% *}" = "$2" ] || { echo "omp has checksum ${sum%% *}, want $2" >&2; exit 1; }
	chmod 0755 "$tmp"
	sync "$tmp"
	mv -f "$tmp" "$new"
fi
ln -sf "$new" "$lib/.link"
mv -f "$lib/.link" "$link"
for old in "$lib"/omp-*; do
	[ "$old" = "$new" ] || ls -l /proc/[0-9]*/exe 2>/dev/null | grep -qF "$old" || rm -f "$old"
done
`
)

// installOMP puts the configured omp into sb's VM unless its record says it
// is there.
func (m *Manager) installOMP(ctx context.Context, sb *sandbox) error {
	sum := m.cfg.OMPSHA256
	if m.record(sb).OMP == sum {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, ompTimeout)
	defer cancel()
	url := "https://github.com/can1357/oh-my-pi/releases/download/v" + m.cfg.OMPVersion + "/omp-linux-x64"
	if _, err := m.guestScript(ctx, sb.id, ompScript, nil, url, sum); err != nil {
		return brief("installing omp "+m.cfg.OMPVersion, err)
	}
	return m.update(sb, func(r *Record) error {
		r.OMP = sum
		return nil
	})
}
