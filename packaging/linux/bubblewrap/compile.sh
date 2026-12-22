#!/bin/sh
# Builds bubblewrap for one architecture, in the image of the Dockerfile here:
#   compile.sh amd64 x86_64
# with musl, linked statically, from the Debian sources in /src.
set -eux
arch=$1 cpu=$2
gnu=$cpu-linux-gnu
work=/build/$arch
mkdir -p "$work/include" "$work/lib" "/out/$arch"

# musl's own compiler wrapper is for the machine it runs on; this is the same
# for $arch. The kernel's headers are the only others it gets.
sed "s/x86_64/$cpu/g" /usr/lib/x86_64-linux-musl/musl-gcc.specs > "$work/musl.specs"
ln -s /usr/include/linux /usr/include/asm-generic "/usr/include/$gnu/asm" "$work/include/"
cat > "$work/cc" <<CC
#!/bin/sh
exec $gnu-gcc -specs $work/musl.specs -idirafter $work/include "\$@"
CC
chmod +x "$work/cc"

cp -r /src/libcap2-*/ "$work/libcap"
make -C "$work/libcap/libcap" CC="$work/cc" AR="$gnu-ar" RANLIB="$gnu-ranlib" \
	OBJCOPY="$gnu-objcopy" BUILD_CC=gcc GPERF=no-gperf libcap.a
mkdir "$work/include/sys"
cp "$work/libcap/libcap/include/sys/capability.h" "$work/include/sys/"
cp "$work/libcap/libcap/libcap.a" "$work/lib/"
cat > "$work/lib/libcap.pc" <<PC
Name: libcap
Description: Linux capabilities
Version: $(dpkg-query -W -f '${Version}' libcap2)
Libs: -L$work/lib -lcap
PC

cat > "$work/cross.ini" <<INI
[binaries]
c = '$work/cc'
strip = '$gnu-strip'
pkg-config = 'pkgconf'
[properties]
pkg_config_libdir = '$work/lib'
[host_machine]
system = 'linux'
cpu_family = '$cpu'
cpu = '$cpu'
endian = 'little'
INI
# bubblewrap takes PATH_MAX for granted, which musl has in limits.h alone.
meson setup --cross-file "$work/cross.ini" --buildtype release \
	-Db_pie=true -Dprefer_static=true -Dc_link_args=-static-pie \
	-Dc_args='-include limits.h' \
	-Dselinux=disabled -Dman=disabled -Dtests=false \
	-Dbash_completion=disabled -Dzsh_completion=disabled \
	"$work/bubblewrap" /src/bubblewrap-*/
meson compile -C "$work/bubblewrap"
"$gnu-strip" -o "/out/$arch/bwrap" "$work/bubblewrap/bwrap"
# One that needs a library would start on some systems alone.
if "$gnu-readelf" -l "/out/$arch/bwrap" | grep INTERP; then exit 1; fi
if "$gnu-readelf" -d "/out/$arch/bwrap" | grep NEEDED; then exit 1; fi
