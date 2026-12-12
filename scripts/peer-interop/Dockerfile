FROM ubuntu:22.04

# The query string gives each pinned package its own CDN cache key, so an edge
# cache holding another build of the same file name cannot be served.
ADD --checksum=sha256:4b0b5a2782f1edb254cc46b889a26d629d619283b9a7aa8787d8266515e3cb2c https://packages.xrplf.org/repository/deb-stable/pool/x/xrpld/xrpld_3.5.0-1_amd64.deb?sha256=4b0b5a2782f1edb254cc46b889a26d629d619283b9a7aa8787d8266515e3cb2c /tmp/xrpld.deb
RUN test "$(dpkg --print-architecture)" = amd64 \
    && dpkg-deb -x /tmp/xrpld.deb / \
    && printf '%s\n' 'f01fc87d519c0737ac31ec2bda01bc93250e15697e957a163c5b87ad84e68bb3  /usr/bin/xrpld' | sha256sum --check \
    && rm /tmp/xrpld.deb \
    && mkdir -p /var/lib/xrpld/db /var/log/xrpld

ENTRYPOINT ["/usr/bin/xrpld", "--conf", "/etc/xrpld/xrpld.cfg", "--fg"]
