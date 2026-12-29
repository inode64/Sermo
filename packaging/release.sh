#!/bin/sh
# Packs the release assets of one architecture from the tree that make install staged in RELEASE_DIR/root-ARCH: a
# tar.gz with that tree and a Debian/Ubuntu .deb, both written to RELEASE_DIR. The names carry no version, so that
# releases/latest/download always finds them.
# Usage: packaging/release.sh VERSION RELEASE_DIR ARCH, where ARCH is amd64 or arm64, as Go and Debian name it.
set -eu

if [ $# -ne 3 ]; then
	echo "usage: $0 VERSION RELEASE_DIR ARCH" >&2
	exit 2
fi

version=$1
release=$2
arch=$3
root=$release/root-$arch
name=sermo-linux-$arch

# Debian versions must start with a digit, and ~ sorts a pre-release such as v1.0.0-rc1 before v1.0.0. What git
# describe adds to the tag, as in v1.0.0-5-g1a2b3c4, names a later build, which + sorts after it.
debversion=$(printf '%s' "${version#v}" | sed -E 's/-([0-9]+)-(g[0-9a-f]+)/+\1.\2/; s/-dirty$/+dirty/; s/-/~/g')
case $debversion in
[0-9]*) ;;
*)
	echo "VERSION $version does not map to a Debian version, which must start with a digit" >&2
	exit 2
	;;
esac

command -v dpkg-deb >/dev/null || {
	echo "dpkg-deb is required to build the .deb package" >&2
	exit 2
}

# The licenses of the libraries that are inside of the programs have to go with them.
# Usage: licenses DIRECTORY PROGRAM...
licenses() {
	directory=$1
	shift
	go version -m "$@" | awk '$1 == "dep" { print $2 }' | sort -u | while read -r module; do
		mkdir -p "$directory/$module"
		find "$(go list -m -f '{{.Dir}}' "$module")" -maxdepth 1 -type f \
			\( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' \) \
			-exec install -m 0644 -t "$directory/$module" {} +
		# This only deletes an empty directory.
		if rmdir "$directory/$module" 2>/dev/null; then
			echo "$module has no license" >&2
			exit 1
		fi
	done
}

# The archives carry the commit time and root ownership, not the build's, so a rebuild is identical.
epoch=$(git log -1 --format=%ct)

doc=$root/usr/share/doc/sermo
mkdir -p "$doc"
install -m 0644 LICENSE "$doc/copyright"
install -m 0644 README.md README.es.md CHANGELOG.md "$doc/"
licenses "$doc/licenses" "$root/usr/bin/sermoctl" "$root/usr/sbin/sermod"
# The dashboard carries lit-html, which is no Go module.
cp -R packaging/licenses/lit-html "$doc/licenses/"

mv "$root" "$release/$name"
tar --sort=name --owner=0 --group=0 --numeric-owner --mode=u=rwX,go=rX --mtime="@$epoch" \
	-C "$release" -cf - "$name" | gzip -9n >"$release/$name.tar.gz"
mv "$release/$name" "$root"

# Debian and Ubuntu run the systemd unit, whose log goes to the journal, so the OpenRC script and the logrotate rule
# of its log stay out of the .deb. The settings are conffiles: an upgrade keeps what the administrator changed.
rm -rf "$root/etc/init.d" "$root/etc/logrotate.d"
chmod -R u=rwX,go=rX "$root"
mkdir -p "$root/DEBIAN"
(cd "$root" && find etc -type f | sort | sed 's|^|/|') >"$root/DEBIAN/conffiles"
size=$(du -sk --apparent-size --exclude=DEBIAN "$root" | cut -f1)
sed -e "s|@VERSION@|$debversion|" -e "s|@ARCH@|$arch|" -e "s|@SIZE@|$size|" packaging/debian/control \
	>"$root/DEBIAN/control"
install -m 0755 packaging/debian/postinst packaging/debian/prerm packaging/debian/postrm "$root/DEBIAN/"
SOURCE_DATE_EPOCH=$epoch dpkg-deb --root-owner-group -Zxz --build "$root" "$release/sermo_$arch.deb"
rm -rf "$root"
