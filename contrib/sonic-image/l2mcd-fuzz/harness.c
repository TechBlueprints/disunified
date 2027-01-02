/*
 * harness.c -- drive l2mcd's own IGMP and MLD receive paths in-process under
 * AddressSanitizer and UndefinedBehaviorSanitizer: a regression runner (main:
 * one named case per finding) and two libFuzzer targets (-DFUZZ_IGMP,
 * -DFUZZ_MLD) whose input is a whole IPv4 or IPv6 packet.
 *
 * The daemon is set up the way it runs: its init functions, then the IPC
 * messages l2mcmgrd sends (port list, snooping config for IPv4 and IPv6 with
 * the VLAN's members, VLAN membership) through its own l2mcd_process_ipc_msg(),
 * then an IGMPv3 and an MLDv2 general query on Ethernet4 so that port is a
 * router port and reports get forwarded (l2mcd_fwd_pkt). Packets then go in
 * through receive_igmp_packet() / receive_mld_packet() built exactly as the
 * socket handlers in l2mcd_system.c build them, each in a heap buffer of
 * exactly the received size, so any read or write past the packet is a report.
 * What the handlers check before that is mirrored here: the fixed tree's
 * l2mcd_igmp_rx_len_ok() when the patched header declares it, else nothing
 * (the unfixed handler trusts the header). Only the APPL_DB sync layer
 * (l2mcd_sync.cpp) is stubbed (stubs.c); transmits are captured, not sent.
 *
 * The ports must exist as interfaces (port setup asks the kernel): run it in
 * a network namespace with dummy links (run.sh does that), never on a host
 * with real ports by these names.
 */
#include "port/l2mcd_system.c"     /* for the static IPC dispatcher (-I <src>) */
#include <sanitizer/lsan_interface.h>
#include <sanitizer/allocator_interface.h>
#include <poll.h>
#include <linux/if_packet.h>

static int vid = 100;                   /* the port-flap cases also run in Vlan4094 */
#define VID vid
static int tag_port1;                   /* port-flap cases: Ethernet8 is a tagged member */
static unsigned not_found_lines;        /* "Interface not found for phy_port" lines l2mcd logged */
static const char *ports[] = { "Ethernet4", "Ethernet8" };
static mld_vlan_node_t *vnode;
static unsigned int port_idx[3];        /* l2mcd's port index per port (2: port-list-breakout's Ethernet40) */
static size_t tx_count, tx_bytes;       /* what l2mcd_fwd_pkt would have sent */
static uint32_t tx_igmp_src;            /* source address of the last IGMP frame sent */
static int tx_ifx[2];                   /* Ethernet4's and Ethernet8's ifindex */
static size_t tx_on[2];                 /* frames sent out of Ethernet4, Ethernet8 */
static int tx_igmp_type = -1;           /* and its IGMP type */
static int addr_order;                  /* query-src cases: Vlan100's address 1 before, 2 after the snooping enable */
extern unsigned stub_l2mc_dels;          /* stubs.c: group-member deletions sent to APPL_DB */
extern char stub_l2mc_del_port[];
extern unsigned stub_l2mc_adds, stub_mrouter_adds, stub_mrouter_dels;
extern char stub_l2mc_add_port[], stub_mrouter_port[];
#define VLAN_ADDR "192.0.2.200"
#define VLAN_ADDR_U32 0xc00002c8u

ssize_t __real_sendto(int, const void *, size_t, int, const struct sockaddr *, socklen_t);
ssize_t __wrap_sendto(int fd, const void *buf, size_t len, int flags,
                      const struct sockaddr *to, socklen_t tolen)
{
    /* packet transmits are counted and dropped; the IPC socket is not used */
    const uint8_t *b = buf;
    size_t off;

    (void)fd; (void)flags; (void)tolen;
    tx_count++;
    tx_bytes += len;
    if (to && to->sa_family == AF_PACKET) {
        int ifx = ((const struct sockaddr_ll *)to)->sll_ifindex;
        if (ifx == tx_ifx[0]) tx_on[0]++;
        if (ifx == tx_ifx[1]) tx_on[1]++;
    }
    /* an untagged or 802.1Q-tagged IPv4 frame carrying IGMP: keep its source */
    for (off = 12; off <= 16 && off + 2 + 24 <= len; off += 4) {
        const uint8_t *ip = b + off + 2;
        if (b[off] != 0x08 || b[off + 1] != 0x00)
            continue;
        if (ip[9] == 2 && (size_t)(off + 2 + (ip[0] & 0x0f) * 4) < len) {
            tx_igmp_src = (uint32_t)ip[12] << 24 | ip[13] << 16 | ip[14] << 8 | ip[15];
            tx_igmp_type = ip[(ip[0] & 0x0f) * 4];
        }
        break;
    }
    return len;
}

/* l2mcd logs through syslog, which nothing receives here: with HARNESS_DEBUG
 * its lines go to stderr instead */
void __real_vsyslog(int, const char *, va_list);
void __wrap_vsyslog(int pri, const char *fmt, va_list ap)
{
    (void)pri;
    if (strstr(fmt, "Interface not found for phy_port"))
        not_found_lines++;
    if (getenv("HARNESS_DEBUG")) {
        vfprintf(stderr, fmt, ap);
        fputc('\n', stderr);
    }
}

static void cfg(int type, int afi, int version, int opcode, int nports)
{
    size_t dlen = sizeof(L2MCD_CONFIG_MSG) + nports * sizeof(PORT_ATTR);
    L2MCD_IPC_MSG *m = calloc(1, sizeof(L2MCD_IPC_MSG) + dlen);
    L2MCD_CONFIG_MSG *c = (L2MCD_CONFIG_MSG *)m->data;
    struct sockaddr_un none;
    int i;

    memset(&none, 0, sizeof(none));
    m->msg_type = type;
    m->msg_len = dlen;
    c->op_code = opcode;
    c->enabled = 1;
    c->afi = afi;
    c->version = version;
    c->query_interval = 125;
    c->last_member_query_interval = 1000;
    c->query_max_response_time = 10;
    c->vlan_id = VID;
    c->count = nports;
    for (i = 0; i < nports; i++) {
        strncpy(c->ports[i].pnames, ports[i], L2MCD_IFNAME_SIZE - 1);
        c->ports[i].oper_state = 1;
        c->ports[i].tagged = i == 1 && tag_port1;
    }
    l2mcd_process_ipc_msg(m, sizeof(L2MCD_IPC_MSG) + dlen, none);
    free(m);
}

/* A one-port message as l2mcmgrd sends it: L2MCD_SNOOP_PORT_LIST_MSG when a
 * port appears in or leaves PORT_TABLE (op 1 add, 0 delete), or
 * L2MCD_VLAN_MEM_TABLE_UPDATE for its membership of Vlan100. */
static void port_msg_type(int type, const char *name, int op, int oper)
{
    size_t dlen = sizeof(L2MCD_CONFIG_MSG) + sizeof(PORT_ATTR);
    L2MCD_IPC_MSG *m = calloc(1, sizeof(L2MCD_IPC_MSG) + dlen);
    L2MCD_CONFIG_MSG *c = (L2MCD_CONFIG_MSG *)m->data;
    struct sockaddr_un none;

    memset(&none, 0, sizeof(none));
    m->msg_type = type;
    m->msg_len = dlen;
    c->op_code = op;
    c->afi = L2MCD_IPV4_AFI;
    c->vlan_id = VID;
    c->count = 1;
    strncpy(c->ports[0].pnames, name, L2MCD_IFNAME_SIZE - 1);
    c->ports[0].oper_state = oper;
    l2mcd_process_ipc_msg(m, sizeof(L2MCD_IPC_MSG) + dlen, none);
    free(m);
}
#define port_msg(name, op, oper) port_msg_type(L2MCD_SNOOP_PORT_LIST_MSG, name, op, oper)

/* Vlan100's address as l2mcmgrd sends it from INTERFACE_TABLE (Vlan100|<addr>/24) */
static void vlan_addr(void)
{
    size_t dlen = sizeof(L2MCD_CONFIG_MSG);
    L2MCD_IPC_MSG *m = calloc(1, sizeof(L2MCD_IPC_MSG) + dlen);
    L2MCD_CONFIG_MSG *c = (L2MCD_CONFIG_MSG *)m->data;
    struct sockaddr_un none;

    memset(&none, 0, sizeof(none));
    m->msg_type = L2MCD_INTERFACE_TABLE_UPDATE;
    m->msg_len = dlen;
    c->op_code = L2MCD_OP_ENABLE;
    c->afi = MLD_IP_IPV4_AFI;
    c->vlan_id = VID;
    c->prefix_length = 24;
    strncpy(c->gaddr, VLAN_ADDR, L2MCD_IP_ADDR_STR_SIZE - 1);
    l2mcd_process_ipc_msg(m, sizeof(L2MCD_IPC_MSG) + dlen, none);
    free(m);
}

static uint16_t csum16(const uint8_t *p, size_t n, uint32_t sum)
{
    for (; n > 1; p += 2, n -= 2)
        sum += (p[0] << 8) | p[1];
    if (n)
        sum += p[0] << 8;
    while (sum >> 16)
        sum = (sum & 0xffff) + (sum >> 16);
    return (uint16_t)~sum;
}

/* ---- IPv4 ---- */

/* Make the IGMP checksum right over [ihl*4, tot_len) when those bytes exist,
 * as a sender would. */
static void fix_igmp_csum(uint8_t *pkt, size_t len)
{
    size_t hl, tl;
    uint16_t c;

    if (len < 20)
        return;
    hl = (pkt[0] & 0x0f) * 4;
    tl = (pkt[2] << 8) | pkt[3];
    if (hl < 20 || tl > len || tl < hl + 4)
        return;
    pkt[hl + 2] = pkt[hl + 3] = 0;
    c = csum16(pkt + hl, tl - hl, 0);
    pkt[hl + 2] = c >> 8;
    pkt[hl + 3] = c & 0xff;
}

/* One IPv4 packet as l2mcd_recv_igmp_msg() hands it on, arriving on port p. */
static void feed_ip4(int p, const uint8_t *data, size_t len)
{
    IP_PARAMETERS ip;
    uint8_t *pkt;

    if (len < 20)       /* the handler reads a 2 KB slot: no heap overrun to see */
        return;
#ifdef L2MCD_STP_STATE
    {   /* as l2mcd_recv_igmp_msg() does, first: the port must be forwarding */
        l2mcd_if_tree_t *t = l2mcd_kif_to_rx_if(if_nametoindex(p < 2 ? ports[p] : "Ethernet40"));
        if (!t || !l2mcd_rx_port_ok(L2MCD_IPV4_AFI, VID, t))
            return;
    }
#endif
#ifdef L2MCD_IGMP_RX_LEN_CHECK
    if (!l2mcd_igmp_rx_len_ok(data, len)) {     /* as l2mcd_recv_igmp_msg() does */
        l2mcd_rx_drop(L2MCD_IPV4_AFI, VID, port_idx[p], "IPv4 header lengths past the bytes received");
        return;
    }
#endif
    pkt = malloc(len);
    memcpy(pkt, data, len);
    memset(&ip, 0, sizeof(ip));
    ip.rx_port_number = vnode->ifindex;
    ip.rx_phy_port_number = port_idx[p];
    ip.rx_vlan_id = VID;
    memcpy(&ip.source_address, pkt + 12, 4);
    memcpy(&ip.destination_address, pkt + 16, 4);
    ip.header_length = (pkt[0] & 0x0f) * 4;
    ip.total_length = (pkt[2] << 8) | pkt[3];
    ip.time_to_live = pkt[8];
    ip.vrf_index = L2MCD_DEFAULT_VRF_IDX;
    ip.data = pkt;
    receive_igmp_packet(&ip);
    free(pkt);
}

/* Build an IPv4 packet around an IGMP message: 24-byte header with router
 * alert, tot_len = claim (0: the real length), checksum made valid over the
 * bytes present. Returns the packet length. */
static size_t mk_ip4(uint8_t *pkt, const uint8_t *msg, size_t mlen, size_t claim,
                  const uint8_t dst[4])
{
    const size_t hl = 24;
    size_t total = hl + mlen;
    uint16_t c;

    memset(pkt, 0, hl);
    pkt[0] = 0x46;
    pkt[2] = (claim ? claim : total) >> 8;
    pkt[3] = (claim ? claim : total) & 0xff;
    pkt[8] = 1;
    pkt[9] = IPPROTO_IGMP;
    pkt[12] = 192; pkt[13] = 0; pkt[14] = 2; pkt[15] = 10;      /* 192.0.2.10 */
    memcpy(pkt + 16, dst, 4);
    pkt[20] = 0x94; pkt[21] = 0x04;
    memcpy(pkt + hl, msg, mlen);
    if (mlen >= 4) {
        pkt[hl + 2] = pkt[hl + 3] = 0;
        c = csum16(pkt + hl, mlen, 0);
        pkt[hl + 2] = c >> 8;
        pkt[hl + 3] = c & 0xff;
    }
    return total;
}

static const uint8_t v3_reports[4] = { 224, 0, 0, 22 };
static const uint8_t all_hosts[4] = { 224, 0, 0, 1 };

/* ---- IPv6 ---- */

/* Make the ICMPv6 checksum right when the header chain lets us find it. */
static void fix_mld_csum(uint8_t *pkt, size_t len)
{
    size_t off, plen, mlen, i;
    uint32_t sum = 0;
    uint16_t c;

    if (len < 40)
        return;
    plen = (pkt[4] << 8) | pkt[5];
    if (40 + plen > len)
        return;
    if (pkt[6] == IPPROTO_HOPOPTS) {
        if (plen < 2)
            return;
        off = 40 + (pkt[41] + 1) * 8;
    } else if (pkt[6] == IPPROTO_ICMPV6) {
        off = 40;
    } else {
        return;
    }
    if (off + 4 > 40 + plen)
        return;
    mlen = 40 + plen - off;
    pkt[off + 2] = pkt[off + 3] = 0;
    for (i = 8; i < 40; i += 2)
        sum += (pkt[i] << 8) | pkt[i + 1];
    sum += mlen + IPPROTO_ICMPV6;
    c = csum16(pkt + off, mlen, sum);
    pkt[off + 2] = c >> 8;
    pkt[off + 3] = c & 0xff;
}

/* One IPv6 packet as l2mcd_recv_mld_msg() hands it on, arriving on port p:
 * the handler's own checks first (length floor, next header 0 or 58). */
static void feed_ip6(int p, const uint8_t *data, size_t len)
{
    IP6_RX_PKT_MSG m;
    uint8_t *pkt;

    if (len < sizeof(IPV6_HEADER) + 2 + sizeof(ICMP6_PSEUDO_HDR_MESSAGE) || len > 2034)
        return;
    if (data[6] != IPPROTO_HOPOPTS && data[6] != IPPROTO_ICMPV6)
        return;
#ifdef L2MCD_STP_STATE
    {   /* as l2mcd_recv_mld_msg() does: the port must be forwarding */
        l2mcd_if_tree_t *t = l2mcd_kif_to_rx_if(if_nametoindex(p < 2 ? ports[p] : "Ethernet40"));
        if (!t || !l2mcd_rx_port_ok(L2MCD_IPV6_AFI, VID, t))
            return;
    }
#endif
    pkt = malloc(len);
    memcpy(pkt, data, len);
    memset(&m, 0, sizeof(m));
    m.ip_param.rx_port_number = vnode->ifindex;
    m.ip_param.rx_physical_port_number = port_idx[p];
    m.ip_param.vrf_index = L2MCD_DEFAULT_VRF_IDX;
    m.ip_param.vlan_id = VID;
    m.ip_param.hop_limit = pkt[7];
    m.ip_param.version = pkt[0] >> 4;
    m.ip_param.next_header = pkt[6];
    m.ip_param.payload_length = (pkt[4] << 8) | pkt[5];
    memcpy(&m.ip_param.source_address, pkt + 8, 16);
    memcpy(&m.ip_param.destination_address, pkt + 24, 16);
    m.pkt_data = pkt;
    m.pkt_size = len;
    receive_mld_packet(&m);
    free(pkt);
}

/* Build an IPv6 packet around an MLD message: 8-byte hop-by-hop header with
 * router alert (hbh 0: none, next header ICMPv6), payload_length = claim
 * (0: the real length), checksum made valid. */
static size_t mk_ip6(uint8_t *pkt, const uint8_t *msg, size_t mlen, int hbh, size_t claim,
                  uint8_t dst_last)
{
    size_t hl = hbh ? 48 : 40;
    size_t total = hl + mlen;

    memset(pkt, 0, hl);
    pkt[0] = 0x60;
    pkt[4] = (claim ? claim : total - 40) >> 8;
    pkt[5] = (claim ? claim : total - 40) & 0xff;
    pkt[6] = hbh ? IPPROTO_HOPOPTS : IPPROTO_ICMPV6;
    pkt[7] = 1;
    pkt[8] = 0xfe; pkt[9] = 0x80; pkt[23] = 0x10;               /* fe80::10 */
    pkt[24] = 0xff; pkt[25] = 0x02; pkt[39] = dst_last;         /* ff02::N */
    if (hbh) {
        pkt[40] = IPPROTO_ICMPV6; pkt[41] = 0;
        pkt[42] = 5; pkt[43] = 2; pkt[44] = 0; pkt[45] = 0;     /* router alert, MLD */
        pkt[46] = 1; pkt[47] = 0;                               /* PadN */
    }
    memcpy(pkt + hl, msg, mlen);
    fix_mld_csum(pkt, total);
    return total;
}

static int setup_daemon(void);

/* What the daemon allocates while being configured is its own business (it
 * drops some of it); LeakSanitizer counts only what packets allocate. */
static int setup(void)
{
    static int done, rc;

    if (done)
        return rc;
    done = 1;
    __lsan_disable();
    rc = setup_daemon();
    __lsan_enable();
    return rc;
}

static int setup_daemon(void)
{
    static uint8_t b[256], q[64];
    size_t n;
    APP_LOG_INIT();
    APP_LOG_SET_LEVEL(getenv("HARNESS_DEBUG") ? APP_LOG_LEVEL_DEBUG : APP_LOG_LEVEL_EMERG);
    if (getenv("HARNESS_LOGARGS") && *getenv("HARNESS_LOGARGS")) {    /* evaluate every per-VLAN log argument, into this file */
        g_l2mcd_pkt_fp = fopen(getenv("HARNESS_LOGARGS"), "w");
        memset(g_l2mcd_pkt_log, 1, sizeof(g_l2mcd_pkt_log));
        g_l2mcd_vlan_log_mask = L2MCD_LOG_MASK_INFO | L2MCD_LOG_MASK_DEBUG | L2MCD_LOG_MASK_PKT;
    }
    if (mld_vdb_init() < 0)
        return -1;
    mcast_igmp_init();
    mcast_mld_init();
    l2mcd_avll_init();
    portdb_init();
    mld_portdb_gvid_hash_init();
    port_ifname_db_init();
    l3_time_freq_init();
    /* as l2mcd_system_init(): an event base with its two priorities (without
     * them every per-port socket fails to register and is dropped), and the
     * per-port receive sockets AF_PACKET */
    g_l2mcd_evbase = event_base_new();
    event_base_priority_init(g_l2mcd_evbase, L2MCD_LIBEV_PRIO_QUEUES);
    g_l2mcd_rx_is_l2_sock = TRUE;
    /* the daemon's netlink socket (run.sh makes Ethernet4 and Ethernet8 ports
     * of a bridge "Bridge" without STP, as on a switch without l2d); the
     * stp-* cases read it with l2mcd_nl_msg() */
    if (l2mcd_nl_init() < 0) {
        fprintf(stderr, "harness: setup failed: netlink\n");
        return -1;
    }
    tx_ifx[0] = if_nametoindex(ports[0]);
    tx_ifx[1] = if_nametoindex(ports[1]);

    cfg(L2MCD_SNOOP_PORT_LIST_MSG, L2MCD_IPV4_AFI, 0, 1, 2);
    if (addr_order == 1)
        vlan_addr();
    cfg(L2MCD_SNOOP_CONFIG_MSG, L2MCD_IPV4_AFI, 3, 1, 2);
    cfg(L2MCD_SNOOP_CONFIG_MSG, L2MCD_IPV6_AFI, 2, 1, 2);
    cfg(L2MCD_VLAN_MEM_TABLE_UPDATE, L2MCD_IPV4_AFI, 0, 1, 2);
    if (addr_order == 2)
        vlan_addr();

    vnode = mld_vdb_vlan_get(VID, MLD_VLAN);
    port_idx[0] = portdb_get_portindex_from_ifname((char *)ports[0]);
    port_idx[1] = portdb_get_portindex_from_ifname((char *)ports[1]);
    if (!vnode || port_idx[0] == NO_SUCH_PORT || port_idx[1] == NO_SUCH_PORT ||
        /* the receive paths index port_list by the ifindex cut to 16 bits (USHORT) */
        !gIgmp.port_list[(USHORT)vnode->ifindex] || !gMld.port_list[(USHORT)vnode->ifindex]) {
        fprintf(stderr, "harness: setup failed: vlan node %p, ports %u %u\n",
                (void *)vnode, port_idx[0], port_idx[1]);
        return -1;
    }

    /* router port on Ethernet4: an IGMPv3 and an MLDv2 general query */
    memset(q, 0, 12);
    q[0] = 0x11; q[1] = 100; q[8] = 2; q[9] = 125;
    n = mk_ip4(b, q, 12, 0, all_hosts);
    b[12] = 192; b[13] = 0; b[14] = 2; b[15] = 1;               /* 192.0.2.1 */
    fix_igmp_csum(b, n);
    feed_ip4(0, b, n);
    memset(q, 0, 28);
    q[0] = 130; q[4] = 0x27; q[5] = 0x10; q[24] = 2; q[25] = 125;
    n = mk_ip6(b, q, 28, 1, 0, 1);
    b[23] = 0x01;                                               /* fe80::1 */
    fix_mld_csum(b, n);
    feed_ip6(0, b, n);
    if (getenv("HARNESS_DEBUG"))
        fprintf(stderr, "harness: Vlan%d ifindex %u, ports %u %u, tx so far %zu\n",
                VID, vnode->ifindex, port_idx[0], port_idx[1], tx_count);
    return 0;
}

#if defined(FUZZ_IGMP) || defined(FUZZ_MLD)
int LLVMFuzzerInitialize(int *argc, char ***argv)
{
    (void)argc; (void)argv;
    if (setup() < 0)
        abort();
    return 0;
}

int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size)
{
    static uint8_t pkt[2048];

    if (size > sizeof(pkt))
        return 0;
    memcpy(pkt, data, size);
#ifdef FUZZ_IGMP
    fix_igmp_csum(pkt, size);
    feed_ip4(1, pkt, size);
#else
    fix_mld_csum(pkt, size);
    feed_ip6(1, pkt, size);
#endif
    return 0;
}
#else
/* ---- regression cases: each must be absorbed with no sanitizer report ---- */
static size_t put16(uint8_t *p, unsigned v) { p[0] = v >> 8; p[1] = v & 0xff; return 2; }

static size_t igmpv3_hdr(uint8_t *b, unsigned num_grps)
{
    memset(b, 0, 8);
    b[0] = 0x22;
    put16(b + 6, num_grps);
    return 8;
}

/* IGMPv3 group record: type, aux words, num_srcs claimed, group 239.1.2.3,
 * then the sources and aux words actually present */
static size_t igmpv3_rec(uint8_t *b, unsigned type, unsigned aux, unsigned claim_srcs,
                         unsigned have_srcs, unsigned have_aux)
{
    size_t n = 8 + 4 * (have_srcs + have_aux);
    unsigned i;

    memset(b, 0, n);
    b[0] = type;
    b[1] = aux;
    put16(b + 2, claim_srcs);
    b[4] = 239; b[5] = 1; b[6] = 2; b[7] = 3;
    for (i = 0; i < have_srcs; i++) {
        b[8 + 4 * i] = 192; b[10 + 4 * i] = 2; b[11 + 4 * i] = 20 + i;
    }
    return n;
}

static size_t mldv2_hdr(uint8_t *b, unsigned num_grps)
{
    memset(b, 0, 8);
    b[0] = 143;
    put16(b + 6, num_grps);
    return 8;
}

/* MLDv2 group record for ff3e::1, sources 2001:db8::N */
static size_t mldv2_rec(uint8_t *b, unsigned type, unsigned aux, unsigned claim_srcs,
                        unsigned have_srcs, unsigned have_aux)
{
    size_t n = 20 + 16 * have_srcs + 4 * have_aux;
    unsigned i;

    memset(b, 0, n);
    b[0] = type;
    b[1] = aux;
    put16(b + 2, claim_srcs);
    b[4] = 0xff; b[5] = 0x3e; b[19] = 0x01;
    for (i = 0; i < have_srcs; i++) {
        b[20 + 16 * i] = 0x20; b[21 + 16 * i] = 0x01; b[22 + 16 * i] = 0x0d; b[23 + 16 * i] = 0xb8;
        b[35 + 16 * i] = 1 + i;
    }
    return n;
}

static void save(const char *name, const uint8_t *pkt, size_t len)
{
    const char *dir = getenv("HARNESS_CORPUS");
    char path[512];
    FILE *f;

    if (!dir)
        return;
    snprintf(path, sizeof(path), "%s/%s/%s", dir, strncmp(name, "mld", 3) ? "igmp" : "mld", name);
    if ((f = fopen(path, "wb"))) {
        fwrite(pkt, 1, len, f);
        fclose(f);
    }
}

/* l2mcd's packet sockets bound to interface ifname (the namespace holds no others) */
static int packet_sockets_on(const char *ifname)
{
    char path[128], line[256];
    unsigned type, proto, iface;
    int ifindex = 0, n = 0;
    FILE *f;

    snprintf(path, sizeof(path), "/sys/class/net/%s/ifindex", ifname);
    if ((f = fopen(path, "r"))) {
        if (fscanf(f, "%d", &ifindex) != 1)
            ifindex = 0;
        fclose(f);
    }
    if (!(f = fopen("/proc/net/packet", "r")))
        return -1;
    while (fgets(line, sizeof(line), f))
        if (sscanf(line, "%*s %*s %u %x %u", &type, &proto, &iface) == 3 && (int)iface == ifindex)
            n++;
    fclose(f);
    return n;
}

/* sockets this process holds */
static int open_sockets(void)
{
    char path[64], target[64];
    int fd, n = 0;
    ssize_t len;

    for (fd = 0; fd < 4096; fd++) {
        snprintf(path, sizeof(path), "/proc/self/fd/%d", fd);
        if ((len = readlink(path, target, sizeof(target) - 1)) > 0) {
            target[len] = 0;
            n += !strncmp(target, "socket:", 7);
        }
    }
    return n;
}

/* The member-* cases (found while testing sonic-l2mcd 0011, 2026-11-15):
 * mcgrp_stop_phy_port() read and cleared pims_mbr_flags of the membership
 * mcgrp_destroy_mbrshp_entry() had just freed, so every way a port's
 * memberships are stopped reached a freed one. Ethernet4 and Ethernet8 join
 * 239.1.2.3 (afi 1) or ff3e::1 (afi 2), then Ethernet8 loses link (leave 0)
 * or leaves Vlan100 (leave 1). Ethernet8's membership must go, with one
 * deletion sent under its name; the group must stay, with Ethernet4's.
 * Returns 0, 1 when the state after is wrong, 2 when the setup failed. */
static int member_stop(int afi, int leave)
{
    static uint8_t m[64], pk[128];
    MCGRP_CLASS *mcgrp = MCGRP_GET_INSTANCE_FROM_VRFINDEX(afi, L2MCD_DEFAULT_VRF_IDX);
    UINT16 vir = (USHORT)vnode->ifindex;
    char ln[L2MCD_IFNAME_SIZE];
    IPV6_ADDRESS a6;
    MADDR_ST g;
    MCGRP_ENTRY *e;
    unsigned dels;
    size_t n, t;
    int p, bad;

    if (afi == L2MCD_IPV4_AFI) {
        mcast_set_ipv4_addr(&g, 0xef010203);                    /* 239.1.2.3 */
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        t = mk_ip4(pk, m, n, 0, v3_reports);
        for (p = 0; p < 2; p++)
            feed_ip4(p, pk, t);
    } else {
        memset(&a6, 0, sizeof(a6));
        a6.address.address8[0] = 0xff; a6.address.address8[1] = 0x3e; a6.address.address8[15] = 1;
        mcast_set_ipv6_addr(&g, &a6);                           /* ff3e::1 */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        t = mk_ip6(pk, m, n, 1, 0, 0x16);
        for (p = 0; p < 2; p++)
            feed_ip6(p, pk, t);
    }
    e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
    fprintf(stderr, "  %s joined by Ethernet4 and Ethernet8: %d member(s)\n",
            mcast_print_addr(&g), e ? (int)e->num_mbr_ports : -1);
    if (!e || e->num_mbr_ports != 2 || !mcgrp_find_mbrshp_entry(e, port_idx[0]) ||
        !mcgrp_find_mbrshp_entry(e, port_idx[1])) {
        fprintf(stderr, "harness: setup failed: the group has not both members\n");
        return 2;
    }
    dels = stub_l2mc_dels;
    if (leave) {
        port_msg_type(L2MCD_VLAN_MEM_TABLE_UPDATE, "Ethernet8", 0, 1);
    } else {
        /* the link event's name, as l2mcd_nl_msg_handler() passes it */
        snprintf(ln, sizeof(ln), "Ethernet8");
        l2mcd_portstate_update(if_nametoindex("Ethernet8"), 0, ln);
    }
    e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
    fprintf(stderr, "  after Ethernet8 %s: %s has %d member(s), Ethernet4's %s, Ethernet8's %s; "
            "%u member deletion(s) sent%s%s\n", leave ? "left Vlan100" : "lost link",
            mcast_print_addr(&g), e ? (int)e->num_mbr_ports : -1,
            e && mcgrp_find_mbrshp_entry(e, port_idx[0]) ? "kept" : "gone",
            e && mcgrp_find_mbrshp_entry(e, port_idx[1]) ? "kept" : "gone",
            stub_l2mc_dels - dels, stub_l2mc_dels != dels ? ", the last under " : "",
            stub_l2mc_dels != dels ? stub_l2mc_del_port : "");
    bad = !e || e->num_mbr_ports != 1 || !mcgrp_find_mbrshp_entry(e, port_idx[0]) ||
          mcgrp_find_mbrshp_entry(e, port_idx[1]) ||
          stub_l2mc_dels - dels != 1 || strcmp(stub_l2mc_del_port, "Ethernet8");
    return bad;
}

/* The *groups-* cases (sonic-l2mcd 0020, found on the DX010 2027-01-01: 36
 * aborts in a night): a port that is the last member of several groups stops.
 * mcgrp_stop_phy_port() walks the VLAN's group tree and deletes each group left
 * without a member; the next step of the walk finds its place again in the
 * changed tree (trav_refresh() in common/avl.c), which compared the entries'
 * first bytes, not their group address, and so went left at every node. It
 * found the next group only on the tree's left edge, where it always is while
 * the lowest group is the one deleted, and aborted on "i != NULL" otherwise.
 * So Ethernet4 and Ethernet8 both join the lowest `kept` groups, which stay, and
 * Ethernet8 alone joins the ones above them, which go when Ethernet8 loses link
 * (leave 0) or leaves Vlan100 (leave 1). With kept 0 (the -all control)
 * every group goes, lowest first, which passed before the fix too.
 * Returns 0, 1 when the state after is wrong, 2 when the setup failed. */
#define WALK_GROUPS 24
static MCGRP_ENTRY *walk_group(int afi, int i, uint8_t *pk, size_t *t)
{
    static uint8_t m[64];
    MCGRP_CLASS *mcgrp = MCGRP_GET_INSTANCE_FROM_VRFINDEX(afi, L2MCD_DEFAULT_VRF_IDX);
    IPV6_ADDRESS a6;
    MADDR_ST g;
    size_t n;

    if (afi == L2MCD_IPV4_AFI) {
        mcast_set_ipv4_addr(&g, 0xef010300 + i + 1);            /* 239.1.3.1, .2 ... */
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        m[n - 2] = 3; m[n - 1] = i + 1;
        if (pk)
            *t = mk_ip4(pk, m, n, 0, v3_reports);
    } else {
        memset(&a6, 0, sizeof(a6));
        a6.address.address8[0] = 0xff; a6.address.address8[1] = 0x3e;
        a6.address.address8[14] = 3; a6.address.address8[15] = i + 1;
        mcast_set_ipv6_addr(&g, &a6);                           /* ff3e::301, ::302 ... */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        m[n - 2] = 3; m[n - 1] = i + 1;
        if (pk)
            *t = mk_ip6(pk, m, n, 1, 0, 0x16);
    }
    return mcgrp_find_group_address_entry(mcgrp, (USHORT)vnode->ifindex, &g);
}

static int group_walk(int afi, int leave, int kept)
{
    static uint8_t pk[128];
    char ln[L2MCD_IFNAME_SIZE];
    MCGRP_ENTRY *e;
    unsigned dels;
    size_t t;
    int i, p, in = 0, wrong = 0;

    for (i = 0; i < WALK_GROUPS; i++)
        for (p = i < kept ? 0 : 1; p < 2; p++) {
            walk_group(afi, i, pk, &t);
            if (afi == L2MCD_IPV4_AFI)
                feed_ip4(p, pk, t);
            else
                feed_ip6(p, pk, t);
        }
    for (i = 0; i < WALK_GROUPS; i++) {
        e = walk_group(afi, i, NULL, NULL);
        in += e && e->num_mbr_ports == (i < kept ? 2 : 1) && mcgrp_find_mbrshp_entry(e, port_idx[1]);
    }
    fprintf(stderr, "  %d of %d groups joined, %d of them by Ethernet4 too\n", in, WALK_GROUPS, kept);
    if (in != WALK_GROUPS) {
        fprintf(stderr, "harness: setup failed: not every group has its members\n");
        return 2;
    }
    dels = stub_l2mc_dels;
    if (leave) {
        port_msg_type(L2MCD_VLAN_MEM_TABLE_UPDATE, "Ethernet8", 0, 1);
    } else {
        snprintf(ln, sizeof(ln), "Ethernet8");
        l2mcd_portstate_update(if_nametoindex("Ethernet8"), 0, ln);
    }
    for (i = 0; i < WALK_GROUPS; i++) {
        e = walk_group(afi, i, NULL, NULL);
        if (i < kept)
            wrong += !e || e->num_mbr_ports != 1 || !mcgrp_find_mbrshp_entry(e, port_idx[0]);
        else
            wrong += e != NULL;
    }
    fprintf(stderr, "  after Ethernet8 %s: %d group(s) not as they should be; %u member deletion(s) sent (want %d)\n",
            leave ? "left Vlan100" : "lost link", wrong, stub_l2mc_dels - dels, WALK_GROUPS);
    return wrong || stub_l2mc_dels - dels != WALK_GROUPS;
}

/* ---- spanning tree: the stp-* cases (sonic-l2mcd 0019; found on the DX010
 * 2026-11-25: a blocking 25G lane to the gateway became a router port and a
 * group member, and the gateway's own queries and reports came back to it).
 * Ethernet4 and Ethernet8 are ports of the bridge "Bridge" (run.sh), which runs
 * no STP; a case sets Ethernet8's bridge port state with ip(8), as mstpd does
 * over netlink, and l2mcd reads the change from its own netlink socket with its
 * own handler. They are written against what l2mcd does, not how, so the tree
 * before 0019 runs them too and fails them (the leak). ---- */
static void static_msg(int afi, const char *group, const char *name);

static void sh(const char *fmt, const char *arg, int n)
{
    char cmd[256];

    snprintf(cmd, sizeof(cmd), fmt, arg, n);
    if (system(cmd) != 0)
        fprintf(stderr, "harness: '%s' failed\n", cmd);
}

/* every link message the kernel has for l2mcd, through l2mcd_nl_msg() */
static void nl_drain(void)
{
    struct pollfd pfd = { .fd = g_l2mcd_nl_fd, .events = POLLIN };

    while (poll(&pfd, 1, 200) > 0)
        l2mcd_nl_msg(g_l2mcd_nl_fd, EV_READ, NULL);
}


/* The state a case gives Ethernet8 when it must not forward: disabled (0).
 * Blocking (4) does not stay on a bridge without STP: the kernel's
 * br_set_port_state() runs br_port_state_selection(), which makes every port
 * but a disabled one forwarding again; only a bridge in user-space STP mode (as
 * mstpd's is) keeps it, and a bridge outside the initial network namespace
 * cannot be in that mode (br_stp_start() calls the bridge-stp helper only
 * there). l2mcd takes every state but forwarding alike; blocking itself is
 * tested on the virtual switch (docs/drivers/sonic.md 11.43). */
#define NOT_FWD 0

static void stp_state(const char *port, int state)     /* BR_STATE_*: 0 disabled, 3 forwarding */
{
    /* as mstpd does: RTM_SETLINK AF_BRIDGE with IFLA_PROTINFO, which the
     * kernel announces in an AF_BRIDGE message (ip link's bridge_slave state
     * option returns success and changes nothing on this kernel) */
    sh("bridge link set dev %s state %d", port, state);
    nl_drain();
}

static int is_rtr(int afi, unsigned idx)
{
    MCGRP_CLASS *mcgrp = MCGRP_GET_INSTANCE_FROM_VRFINDEX(afi, L2MCD_DEFAULT_VRF_IDX);
    MCGRP_L3IF *vport = (afi == L2MCD_IPV4_AFI ? gIgmp.port_list : gMld.port_list)[(USHORT)vnode->ifindex];

    return vport && mcgrp_find_rtr_port_entry(mcgrp, vport, idx) != NULL;
}

static MCGRP_MBRSHP *member(int afi, unsigned idx)
{
    MCGRP_CLASS *mcgrp = MCGRP_GET_INSTANCE_FROM_VRFINDEX(afi, L2MCD_DEFAULT_VRF_IDX);
    IPV6_ADDRESS a6;
    MADDR_ST g;
    MCGRP_ENTRY *e;

    memset(&a6, 0, sizeof(a6));
    a6.address.address8[0] = 0xff; a6.address.address8[1] = 0x3e; a6.address.address8[15] = 1;
    if (afi == L2MCD_IPV4_AFI)
        mcast_set_ipv4_addr(&g, 0xef010203);                    /* 239.1.2.3 */
    else
        mcast_set_ipv6_addr(&g, &a6);                           /* ff3e::1 */
    e = mcgrp_find_group_address_entry(mcgrp, (USHORT)vnode->ifindex, &g);
    return e ? mcgrp_find_mbrshp_entry(e, idx) : NULL;
}

/* a report of 239.1.2.3 (ff3e::1) on port p */
static void report(int afi, int p)
{
    static uint8_t m[64], pk[128];
    size_t n, t;

    if (afi == L2MCD_IPV4_AFI) {
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        t = mk_ip4(pk, m, n, 0, v3_reports);
        feed_ip4(p, pk, t);
    } else {
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        t = mk_ip6(pk, m, n, 1, 0, 0x16);
        feed_ip6(p, pk, t);
    }
}

/* a general query from a querier behind port p (192.0.2.1+p, fe80::1+p) */
static void query(int afi, int p)
{
    static uint8_t b[256], q[64];
    size_t n;

    if (afi == L2MCD_IPV4_AFI) {
        memset(q, 0, 12);
        q[0] = 0x11; q[1] = 100; q[8] = 2; q[9] = 125;
        n = mk_ip4(b, q, 12, 0, all_hosts);
        b[12] = 192; b[13] = 0; b[14] = 2; b[15] = 1 + p;
        fix_igmp_csum(b, n);
        feed_ip4(p, b, n);
    } else {
        memset(q, 0, 28);
        q[0] = 130; q[4] = 0x27; q[5] = 0x10; q[24] = 2; q[25] = 125;
        n = mk_ip6(b, q, 28, 1, 0, 1);
        b[23] = 0x01 + p;
        fix_mld_csum(b, n);
        feed_ip6(p, b, n);
    }
}

static void mrouter_msg(int afi, const char *name)
{
    size_t dlen = sizeof(L2MCD_CONFIG_MSG) + sizeof(PORT_ATTR);
    L2MCD_IPC_MSG *msg = calloc(1, sizeof(L2MCD_IPC_MSG) + dlen);
    L2MCD_CONFIG_MSG *c = (L2MCD_CONFIG_MSG *)msg->data;
    struct sockaddr_un none;

    memset(&none, 0, sizeof(none));
    msg->msg_type = L2MCD_SNOOP_MROUTER_CONFIG_MSG;
    msg->msg_len = dlen;
    c->op_code = 1;
    c->afi = afi;
    c->vlan_id = VID;
    c->count = 1;
    strncpy(c->ports[0].pnames, name, L2MCD_IFNAME_SIZE - 1);
    c->ports[0].oper_state = 1;
    l2mcd_process_ipc_msg(msg, sizeof(L2MCD_IPC_MSG) + dlen, none);
    free(msg);
}

#define STP_CHECK(cond, what) do { int ok_ = (cond); fprintf(stderr, "  %-4s %s\n", ok_ ? "ok" : "FAIL", what); bad |= !ok_; } while (0)

/* kind 0 rx: Ethernet8 blocking hears a querier and a report: neither may make
 * it a router port or a member, and neither may be forwarded out of Ethernet4.
 * kind 1 tx: Ethernet8 blocking; a query on Ethernet4, l2mcd's own general
 * query, a report on Ethernet4 after Ethernet8 is made a static router port:
 * nothing may leave Ethernet8, and the static router port must not be made;
 * Ethernet8 forwarding again: the static router port is made and the query
 * leaves it (the control: the case sees a transmit on Ethernet8).
 * kind 2 leave: Ethernet8 forwarding is a member and a router port; blocking,
 * it is neither, with one member and one router-port deletion under its name.
 * kind 3 static: a static group on Ethernet8 not forwarding is kept, not made; made
 * when it forwards, gone when it blocks, back when it forwards.
 * kind 4 unknown: Ethernet8 taken out of the bridge (no state: not
 * forwarding) and put back (a bridge without STP: forwarding).
 * kind 5 off: no state ever set (a bridge without STP, as with l2d off or a
 * stock image): Ethernet8 learns, routes and is sent to as before.
 * Returns 0, or 1 with the failed checks printed. */
static int stp_case(int afi, int kind)
{
    unsigned adds, dels, radds, rdels;
    int bad = 0;

    switch (kind) {
    case 0:
        stp_state("Ethernet8", NOT_FWD);
        tx_on[0] = tx_on[1] = 0;
        query(afi, 1);
        report(afi, 1);
        fprintf(stderr, "  Ethernet8 not forwarding heard a query and a report: router port %d, member %d, sent on Ethernet4 %zu\n",
                is_rtr(afi, port_idx[1]), member(afi, port_idx[1]) != NULL, tx_on[0]);
        STP_CHECK(!is_rtr(afi, port_idx[1]), "Ethernet8 is no router port");
        STP_CHECK(!member(afi, port_idx[1]), "Ethernet8 is no member");
        STP_CHECK(tx_on[0] == 0, "nothing from Ethernet8 forwarded out of Ethernet4");
        stp_state("Ethernet8", 3);
        report(afi, 1);
        STP_CHECK(member(afi, port_idx[1]) != NULL, "forwarding again, Ethernet8's report makes it a member (the control)");
        break;
    case 1:
        stp_state("Ethernet8", NOT_FWD);
        tx_on[0] = tx_on[1] = 0;
        query(afi, 0);
        fprintf(stderr, "  a query on Ethernet4: sent on Ethernet8 %zu\n", tx_on[1]);
        STP_CHECK(tx_on[1] == 0, "a query from Ethernet4 is not sent out of blocking Ethernet8");
        if (afi == L2MCD_IPV4_AFI) {
            tx_on[0] = tx_on[1] = 0;
            igmp_send_general_query(IGMP_GET_INSTANCE_FROM_VRFINDEX(IPVRF_DEFAULT_VRF_IDX),
                                    (USHORT)vnode->ifindex, PORT_INDEX_INVALID, 3, 0, 100);
            fprintf(stderr, "  l2mcd's general query: sent on Ethernet4 %zu, Ethernet8 %zu\n", tx_on[0], tx_on[1]);
            STP_CHECK(tx_on[1] == 0 && tx_on[0] > 0, "l2mcd's own query leaves Ethernet4, not Ethernet8");
        }
        mrouter_msg(afi, "Ethernet8");
        STP_CHECK(!is_rtr(afi, port_idx[1]), "a static router port on blocking Ethernet8 is not made");
        tx_on[0] = tx_on[1] = 0;
        report(afi, 0);
        STP_CHECK(tx_on[1] == 0, "a report from Ethernet4 is not sent out of Ethernet8");
        stp_state("Ethernet8", 3);
        STP_CHECK(is_rtr(afi, port_idx[1]), "forwarding, Ethernet8 is the static router port");
        tx_on[0] = tx_on[1] = 0;
        query(afi, 0);
        fprintf(stderr, "  forwarding again, a query on Ethernet4: sent on Ethernet8 %zu\n", tx_on[1]);
        STP_CHECK(tx_on[1] > 0, "forwarding, the query leaves Ethernet8 (the control)");
        break;
    case 2:
        report(afi, 1);
        query(afi, 1);
        if (!member(afi, port_idx[1]) || !is_rtr(afi, port_idx[1])) {
            fprintf(stderr, "harness: setup failed: forwarding Ethernet8 is not a member and a router port\n");
            return 2;
        }
        dels = stub_l2mc_dels; rdels = stub_mrouter_dels;
        stp_state("Ethernet8", NOT_FWD);
        fprintf(stderr, "  Ethernet8 not forwarding: router port %d, member %d; %u member and %u router-port deletion(s) sent, the last under %s/%s\n",
                is_rtr(afi, port_idx[1]), member(afi, port_idx[1]) != NULL, stub_l2mc_dels - dels,
                stub_mrouter_dels - rdels, stub_l2mc_del_port, stub_mrouter_port);
        STP_CHECK(!member(afi, port_idx[1]) && stub_l2mc_dels - dels == 1 && !strcmp(stub_l2mc_del_port, "Ethernet8"),
                  "Ethernet8's membership is deleted, in APPL_DB too");
        STP_CHECK(!is_rtr(afi, port_idx[1]) && stub_mrouter_dels - rdels >= 1 && !strcmp(stub_mrouter_port, "Ethernet8"),
                  "Ethernet8's router port entry is deleted, in APPL_DB too");
        adds = stub_l2mc_adds; radds = stub_mrouter_adds;
        stp_state("Ethernet8", 3);
        STP_CHECK(!member(afi, port_idx[1]) && !is_rtr(afi, port_idx[1]) && stub_l2mc_adds == adds && stub_mrouter_adds == radds,
                  "forwarding again, nothing learned comes back until it is heard again");
        break;
    case 3:
        stp_state("Ethernet8", NOT_FWD);
        adds = stub_l2mc_adds;
        static_msg(afi, afi == L2MCD_IPV4_AFI ? "239.1.2.3" : "ff3e::1", "Ethernet8");
        fprintf(stderr, "  static group on Ethernet8 not forwarding: member %d, %u addition(s)%s%s\n",
                member(afi, port_idx[1]) != NULL, stub_l2mc_adds - adds,
                stub_l2mc_adds != adds ? ", the last under " : "", stub_l2mc_adds != adds ? stub_l2mc_add_port : "");
        STP_CHECK(!member(afi, port_idx[1]) && stub_l2mc_adds == adds, "the static member is not made while Ethernet8 blocks");
        stp_state("Ethernet8", 3);
        STP_CHECK(member(afi, port_idx[1]) && member(afi, port_idx[1])->static_mmbr, "forwarding, Ethernet8 is a static member");
        stp_state("Ethernet8", NOT_FWD);
        STP_CHECK(!member(afi, port_idx[1]), "blocking again, it is not");
        stp_state("Ethernet8", 3);
        STP_CHECK(member(afi, port_idx[1]) && member(afi, port_idx[1])->static_mmbr, "forwarding again, it is a static member again");
        break;
    case 4:
        sh("ip link set dev %s nomaster%.0d", "Ethernet8", 0);
        nl_drain();
        report(afi, 1);
        STP_CHECK(!member(afi, port_idx[1]), "out of the bridge (no state), Ethernet8's report makes no member");
        sh("ip link set dev %s master Bridge%.0d", "Ethernet8", 0);
        nl_drain();
        report(afi, 1);
        STP_CHECK(member(afi, port_idx[1]) != NULL, "back in a bridge without STP, it does");
        break;
    case 5:
        report(afi, 1);
        query(afi, 1);
        tx_on[0] = tx_on[1] = 0;
        query(afi, 0);
        STP_CHECK(member(afi, port_idx[1]) && is_rtr(afi, port_idx[1]) && tx_on[1] > 0,
                  "without STP, Ethernet8 is a member, a router port, and sent to");
        break;
    }
#ifdef L2MCD_STP_STATE
    fprintf(stderr, "  l2mcd: not-fwd %u received, %u not sent\n", g_rx_stats_not_fwd, g_tx_stats_not_fwd);
#endif
    return bad;
}

/* A static row as l2mcmgrd sends it from CFG_L2MC_STATIC_MEMBER_TABLE
 * (Vlan100|<group>|<port>): L2MCD_SNOOP_STATIC_CONFIG_MSG, op 1 set */
static void static_msg(int afi, const char *group, const char *name)
{
    size_t dlen = sizeof(L2MCD_CONFIG_MSG) + sizeof(PORT_ATTR);
    L2MCD_IPC_MSG *msg = calloc(1, sizeof(L2MCD_IPC_MSG) + dlen);
    L2MCD_CONFIG_MSG *c = (L2MCD_CONFIG_MSG *)msg->data;
    struct sockaddr_un none;

    memset(&none, 0, sizeof(none));
    msg->msg_type = L2MCD_SNOOP_STATIC_CONFIG_MSG;
    msg->msg_len = dlen;
    c->op_code = 1;
    c->afi = afi;
    c->vlan_id = VID;
    c->count = 1;
    snprintf(c->gaddr, sizeof(c->gaddr), "%s", group);
    snprintf(c->saddr, sizeof(c->saddr), "%s", afi == L2MCD_IPV4_AFI ? "0.0.0.0" : "::");
    strncpy(c->ports[0].pnames, name, L2MCD_IFNAME_SIZE - 1);
    c->ports[0].oper_state = 1;
    l2mcd_process_ipc_msg(msg, sizeof(L2MCD_IPC_MSG) + dlen, none);
    free(msg);
}

/* l2mcd's clock (read_tb_sec(): CLOCK_MONOTONIC less l3_ref_time) and its
 * one-second wheel timer (l2mcd_100ms_timer() ticks it every tenth call),
 * run forward together one second at a time */
static void advance(int afi, unsigned secs)
{
    while (secs--) {
        l3_ref_time -= 1000;
        mcgrp_service_wheel_timer(afi);
    }
}

/* "in" with a static membership, "in" learned only, or "out" */
static const char *static_state(MCGRP_ENTRY *e, unsigned idx)
{
    MCGRP_MBRSHP *mb = e ? mcgrp_find_mbrshp_entry(e, idx) : NULL;

    return !mb ? "out" : mb->static_mmbr ? "in (static)" : "in (learned)";
}

/* The static-member cases (found on the DX010, 2026-11-15): the uplink's
 * static membership of Vlan4094's reserved groups aged out 260 s (the group
 * membership time) after its last refresh, and never came back. A looped test
 * cage, a static member of the same groups, had lost link: mcgrp_stop_phy_port()
 * stopped each group's static refresh timer, which renews every port of the
 * static group, not only the stopped one. Here Ethernet4 and Ethernet8 are
 * static members of 239.1.2.3 (afi 1) or ff3e::1 (afi 2). kind 0: Ethernet8
 * loses link; kind 1 (a control): Ethernet4 also reports the group and no link
 * changes. Then 600 s pass (four refreshes, two membership times). Ethernet4 must
 * stay a static member, with no deletion sent, and a port without link must
 * not be made a member by the refresh; with kind 0 Ethernet8's link then comes
 * back, and it must be a static member again and stay one for another 300 s.
 * Returns 0, 1 when the state after is wrong, 2 when the setup failed. */
static int static_age(int afi, int kind)
{
    static uint8_t m[64], pk[128];
    MCGRP_CLASS *mcgrp = MCGRP_GET_INSTANCE_FROM_VRFINDEX(afi, L2MCD_DEFAULT_VRF_IDX);
    UINT16 vir = (USHORT)vnode->ifindex;
    const char *group = afi == L2MCD_IPV4_AFI ? "239.1.2.3" : "ff3e::1";
    char ln[L2MCD_IFNAME_SIZE];
    IPV6_ADDRESS a6;
    MADDR_ST g;
    MCGRP_ENTRY *e;
    unsigned dels;
    size_t n, t;
    int bad = 0;

    memset(&a6, 0, sizeof(a6));
    a6.address.address8[0] = 0xff; a6.address.address8[1] = 0x3e; a6.address.address8[15] = 1;
    if (afi == L2MCD_IPV4_AFI)
        mcast_set_ipv4_addr(&g, 0xef010203);                    /* 239.1.2.3 */
    else
        mcast_set_ipv6_addr(&g, &a6);                           /* ff3e::1 */
    static_msg(afi, group, "Ethernet4");
    static_msg(afi, group, "Ethernet8");
    e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
    fprintf(stderr, "  %s static on Ethernet4 and Ethernet8: Ethernet4 %s, Ethernet8 %s\n",
            group, static_state(e, port_idx[0]), static_state(e, port_idx[1]));
    if (!e || strcmp(static_state(e, port_idx[0]), "in (static)") ||
        strcmp(static_state(e, port_idx[1]), "in (static)")) {
        fprintf(stderr, "harness: setup failed: the group has not both static members\n");
        return 2;
    }
    if (kind == 0) {
        snprintf(ln, sizeof(ln), "Ethernet8");
        l2mcd_portstate_update(if_nametoindex("Ethernet8"), 0, ln);
        e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
        fprintf(stderr, "  after Ethernet8 lost link: Ethernet4 %s, Ethernet8 %s\n",
                static_state(e, port_idx[0]), static_state(e, port_idx[1]));
    } else {
        /* Ethernet4 reports the group too (as the LAN reports the reserved groups) */
        if (afi == L2MCD_IPV4_AFI) {
            n = igmpv3_hdr(m, 1);
            n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
            t = mk_ip4(pk, m, n, 0, v3_reports);
            feed_ip4(0, pk, t);
        } else {
            n = mldv2_hdr(m, 1);
            n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
            t = mk_ip6(pk, m, n, 1, 0, 0x16);
            feed_ip6(0, pk, t);
        }
        e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
        fprintf(stderr, "  after Ethernet4's report: Ethernet4 %s, Ethernet8 %s\n",
                static_state(e, port_idx[0]), static_state(e, port_idx[1]));
    }
    dels = stub_l2mc_dels;
    advance(afi, 600);
    e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
    fprintf(stderr, "  600 s later: Ethernet4 %s, Ethernet8 %s; %u member deletion(s) sent%s%s\n",
            static_state(e, port_idx[0]), static_state(e, port_idx[1]), stub_l2mc_dels - dels,
            stub_l2mc_dels != dels ? ", the last under " : "", stub_l2mc_dels != dels ? stub_l2mc_del_port : "");
    bad |= strcmp(static_state(e, port_idx[0]), "in (static)") || stub_l2mc_dels != dels;
    if (kind == 0) {
        bad |= strcmp(static_state(e, port_idx[1]), "out") != 0;
        snprintf(ln, sizeof(ln), "Ethernet8");
        l2mcd_portstate_update(if_nametoindex("Ethernet8"), 1, ln);
        e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
        fprintf(stderr, "  Ethernet8's link back: Ethernet4 %s, Ethernet8 %s\n",
                static_state(e, port_idx[0]), static_state(e, port_idx[1]));
        bad |= strcmp(static_state(e, port_idx[1]), "in (static)") != 0;
        dels = stub_l2mc_dels;
        advance(afi, 300);
        e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
        fprintf(stderr, "  300 s later: Ethernet4 %s, Ethernet8 %s; %u member deletion(s) sent\n",
                static_state(e, port_idx[0]), static_state(e, port_idx[1]), stub_l2mc_dels - dels);
        bad |= strcmp(static_state(e, port_idx[0]), "in (static)") ||
               strcmp(static_state(e, port_idx[1]), "in (static)") || stub_l2mc_dels != dels;
    } else {
        bad |= strcmp(static_state(e, port_idx[1]), "in (static)") != 0;
    }
    return bad;
}

/* The port-no-name cases (found on the DX010, 2026-11-15): l2mcd aborted on an
 * uncaught std::logic_error ("basic_string: construction from null is not
 * valid"). An IGMPv3 report had arrived on a receive socket whose port index
 * had lost its name in portdb -- a breakout had numbered other ports under
 * Ethernet0's index, then deleted the name there -- and receive_igmp_packet()
 * passed portdb_get_ifname_from_portindex()'s NULL to l2mcd_is_peerlink(),
 * which makes a std::string of it. Here Ethernet8's name is taken out of
 * portdb (its tree and sockets stay, as on the switch), then one message of
 * the given type arrives on it. kind: 0 IGMPv2 report, 1 IGMPv3 report,
 * 2 IGMPv2 leave, 3 MLDv1 report, 4 MLDv2 report, 5 MLDv1 done. It must be
 * dropped and counted (rx_bad_if), not forwarded, and make no membership.
 * Returns 0, 1 when it was not dropped so, 2 when the setup failed. */
static int no_name(int kind)
{
    static uint8_t m[64], pk[128];
    static const uint8_t grp4[4] = { 239, 1, 2, 3 }, all_routers[4] = { 224, 0, 0, 2 };
    int afi = kind < 3 ? L2MCD_IPV4_AFI : L2MCD_IPV6_AFI;
    MCGRP_CLASS *mcgrp = MCGRP_GET_INSTANCE_FROM_VRFINDEX(afi, L2MCD_DEFAULT_VRF_IDX);
    UINT16 vir = (USHORT)vnode->ifindex;
    char name[L2MCD_IFNAME_SIZE];
    l2mcd_if_tree_t *t = l2mcd_if_to_kif(port_idx[1]);
    unsigned bad_if;
    IPV6_ADDRESS a6;
    MCGRP_ENTRY *e;
    MADDR_ST g;
    size_t n = 0, len = 0, tx;
    char *nm;

    snprintf(name, sizeof(name), "Ethernet8");
    if (!t || portdb_delete_ifname(name) || portdb_get_ifname_from_portindex(port_idx[1])) {
        fprintf(stderr, "harness: setup failed: Ethernet8's tree %p, its name not removed\n", (void *)t);
        return 2;
    }
    fprintf(stderr, "  Ethernet8: index %u has no name now; its tree (kif %d, igmp fd %d) stays\n",
            port_idx[1], (int)t->kif, t->igmp_sock_fd);
    memset(m, 0, sizeof(m));
    memset(&a6, 0, sizeof(a6));
    a6.address.address8[0] = 0xff; a6.address.address8[1] = 0x3e; a6.address.address8[15] = 1;
    if (afi == L2MCD_IPV4_AFI)
        mcast_set_ipv4_addr(&g, 0xef010203);                    /* 239.1.2.3 */
    else
        mcast_set_ipv6_addr(&g, &a6);                           /* ff3e::1 */
    switch (kind) {
    case 0:                                                     /* IGMPv2 report to the group */
    case 2:                                                     /* IGMPv2 leave to all routers */
        m[0] = kind ? 0x17 : 0x16;
        memcpy(m + 4, grp4, 4);
        len = mk_ip4(pk, m, 8, 0, kind ? all_routers : grp4);
        break;
    case 1:                                                     /* IGMPv3 report, one EXCLUDE {} record */
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        len = mk_ip4(pk, m, n, 0, v3_reports);
        break;
    case 3:                                                     /* MLDv1 report to the group */
    case 5:                                                     /* MLDv1 done to all routers */
        m[0] = kind == 3 ? 131 : 132;
        memcpy(m + 8, a6.address.address8, 16);
        len = mk_ip6(pk, m, 24, 1, 0, 2);
        if (kind == 3)
            memcpy(pk + 24, a6.address.address8, 16);
        fix_mld_csum(pk, len);
        break;
    case 4:                                                     /* MLDv2 report, one EXCLUDE {} record */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        len = mk_ip6(pk, m, n, 1, 0, 0x16);
        break;
    }
    bad_if = mcgrp->rx_bad_if;
    tx = tx_count;
    if (afi == L2MCD_IPV4_AFI)
        feed_ip4(1, pk, len);
    else
        feed_ip6(1, pk, len);
    e = mcgrp_find_group_address_entry(mcgrp, vir, &g);
    nm = portdb_get_ifname_from_portindex(port_idx[1]);
    fprintf(stderr, "  after the message: rx_bad_if %u (was %u), %s membership at index %u, forwarded %zu, index named %s\n",
            mcgrp->rx_bad_if, bad_if, e && mcgrp_find_mbrshp_entry(e, port_idx[1]) ? "a" : "no",
            port_idx[1], tx_count - tx, nm ? nm : "(none)");
    return mcgrp->rx_bad_if != bad_if + 1 || (e && mcgrp_find_mbrshp_entry(e, port_idx[1])) || tx_count != tx;
}

/* The portdb-* cases (2026-11-16, from l2mcd's core of 2026-11-15, where a
 * freed "Ethernet115" string was still the key of Ethernet0's index):
 * portdb_add_ifname() put a name at an index without looking at either map.
 * A second name at a named index replaced the index's name but left the
 * first name a key of it, and portdb_delete_ifname() of the first name then
 * freed the second name's string, still a key: the next look-up that compared
 * against it read freed memory. The same name at a second index moved the
 * name's index and left the first index named; the same name twice at its own
 * index lost the first string (mld_if_snoop_set() adds "VLAN<vid>" once per
 * address family): the delete took the first string's key out and freed the
 * second. LeakSanitizer does not see that loss, because the hash leaves a deleted
 * key's pointer in its slot, so the case counts ASan's allocated bytes across
 * the two adds and the delete. kind: 0 a second name at a named index, 1 the name at a
 * second index, 2 the name twice at its own index. Indexes 4000 and 4001 are
 * free (no VLAN but 100 is set up, and ports start at 4096); the names are past
 * port_ifname_db_init()'s Ethernet511. After each step every name and index the
 * case used must agree both ways, and after the deletes the db must be as it
 * was, with no byte still allocated. Returns 0, 1 when it is not so, 2 when the
 * setup failed. */
static int portdb_agrees(unsigned idx, const char *name)    /* 1: idx is name's, both ways */
{
    char *nm = portdb_get_ifname_from_portindex(idx);

    if (!name)
        return !nm;
    return nm && !strcmp(nm, name) && portdb_get_portindex_from_ifname((char *)name) == idx;
}

static void portdb_show(const char *when, unsigned i, unsigned j, char *a, char *b)
{
    char *ni = portdb_get_ifname_from_portindex(i), *nj = portdb_get_ifname_from_portindex(j);
    unsigned ia = portdb_get_portindex_from_ifname(a), ib = portdb_get_portindex_from_ifname(b);

    fprintf(stderr, "  %s: index %u is %s, index %u is %s; %s has index %d, %s has index %d\n", when,
            i, ni ? ni : "(none)", j, nj ? nj : "(none)",
            a, ia == NO_SUCH_PORT ? -1 : (int)ia, b, ib == NO_SUCH_PORT ? -1 : (int)ib);
}

static int portdb_overlap(int kind)
{
    static const char *what[] = { "a second name at a named index", "the name at a second index",
                                  "the name twice at its own index" };
    char a[L2MCD_IFNAME_SIZE], b[L2MCD_IFNAME_SIZE];
    unsigned i = 4000, j = 4001, at = kind == 1 ? j : i;
    int ra, rb, rd, bad = 0;
    size_t held = __sanitizer_get_current_allocated_bytes();

    snprintf(a, sizeof(a), "Ethernet900");
    snprintf(b, sizeof(b), kind == 0 ? "Ethernet901" : "Ethernet900");
    if (!portdb_agrees(i, NULL) || !portdb_agrees(j, NULL) ||
        portdb_get_portindex_from_ifname(a) != NO_SUCH_PORT || portdb_get_portindex_from_ifname(b) != NO_SUCH_PORT) {
        fprintf(stderr, "harness: setup failed: index %u or %u, or %s or %s, is in the port db\n", i, j, a, b);
        return 2;
    }
    ra = portdb_add_ifname(a, strlen(a) + 1, i);
    rb = portdb_add_ifname(b, strlen(b) + 1, at);
    fprintf(stderr, "  %s: %s at %u: rc %d; %s at %u: rc %d (want %d)\n", what[kind], a, i, ra, b, at, rb,
            kind == 2 ? 0 : -1);
    portdb_show("then", i, j, a, b);
    /* the first name keeps its index; a refused add changes nothing */
    bad |= ra != 0 || rb != (kind == 2 ? 0 : -1) || !portdb_agrees(i, a) || !portdb_agrees(j, NULL);
    if (kind == 0)
        bad |= portdb_get_portindex_from_ifname(b) != NO_SUCH_PORT;
    rd = portdb_delete_ifname(a);
    /* the first look-up of the second name is the read of its freed string */
    portdb_show("after deleting the first name", i, j, a, b);
    bad |= rd != 0 || !portdb_agrees(i, NULL) || !portdb_agrees(j, NULL) ||
           portdb_get_portindex_from_ifname(a) != NO_SUCH_PORT || portdb_get_portindex_from_ifname(b) != NO_SUCH_PORT;
    if (kind == 0) {
        /* the index is free again: the second name takes it, and goes */
        rb = portdb_add_ifname(b, strlen(b) + 1, i);
        bad |= rb != 0 || !portdb_agrees(i, b);
        rd = portdb_delete_ifname(b);
        bad |= rd != 0 || !portdb_agrees(i, NULL) || portdb_get_portindex_from_ifname(b) != NO_SUCH_PORT;
        portdb_show("then the second name added at the index and deleted", i, j, a, b);
    }
    held = __sanitizer_get_current_allocated_bytes() - held;
    fprintf(stderr, "  bytes still allocated: %zu\n", held);
    bad |= held != 0;
    return bad;
}

/* The port-flap cases (sonic-l2mcd 0017, found on the DX010 2026-11-16):
 * mcgrp_stop_phy_port() took a VLAN numbered 2048..4094 for a GRE tunnel port
 * (is_ip_tnnl_port() is 2048..10240) and set the stopping port's entry to
 * PORT_INDEX_INVALID, left in the VLAN's port list; the link-up then made a
 * second entry, without the tagged flag. Ethernet8, a tagged member, loses
 * link and gets it back three times. Each class's port list must then hold
 * one entry per port and none at PORT_INDEX_INVALID, Ethernet8's up and still
 * tagged; an IGMP and an MLD general query on Ethernet4 must each be forwarded
 * to Ethernet8 once, with no "Interface not found for phy_port" line. Run in
 * Vlan4094 (port-flap-vlan4094) and in Vlan100 (port-flap-vlan100, the
 * control). Returns 0, or 1 when the state after is wrong. */
static int port_flap(void)
{
    static uint8_t b[256], q[64];
    UINT16 vir = (USHORT)vnode->ifindex;
    char ln[L2MCD_IFNAME_SIZE];
    size_t n, sent;
    int afi, k, bad = 0;

    for (k = 0; k < 3; k++) {
        /* the link event's name, as l2mcd_nl_msg_handler() passes it */
        snprintf(ln, sizeof(ln), "Ethernet8");
        l2mcd_portstate_update(if_nametoindex("Ethernet8"), 0, ln);
        l2mcd_portstate_update(if_nametoindex("Ethernet8"), 1, ln);
    }
    for (afi = L2MCD_IPV4_AFI; afi <= L2MCD_IPV6_AFI; afi++) {
        MCGRP_L3IF *v = afi == L2MCD_IPV4_AFI ? gIgmp.port_list[vir] : gMld.port_list[vir];
        MCGRP_PORT_ENTRY *e, *p8 = NULL;
        unsigned total = 0, at[2] = { 0, 0 }, dead = 0;

        for (e = v->phy_port_list; e; e = e->next) {
            total++;
            at[0] += e->phy_port_id == port_idx[0];
            at[1] += e->phy_port_id == port_idx[1];
            dead += e->phy_port_id == PORT_INDEX_INVALID;
            if (e->phy_port_id == port_idx[1])
                p8 = e;
        }
        fprintf(stderr, "  Vlan%d %s port list after 3 link-downs and link-ups of Ethernet8: %u entr%s, "
                "Ethernet4 %u, Ethernet8 %u (up %d, tagged %d), at PORT_INDEX_INVALID %u\n",
                VID, afi == L2MCD_IPV4_AFI ? "IGMP" : "MLD", total, total == 1 ? "y" : "ies", at[0], at[1],
                p8 ? (int)p8->is_up : -1, p8 ? (int)p8->tagged : -1, dead);
        bad |= total != 2 || at[0] != 1 || at[1] != 1 || dead || !p8 || !p8->is_up || !p8->tagged;
    }
    /* l2mcd's ERR lines reach the log wrapper, which counts the one looked for */
    APP_LOG_SET_LEVEL(APP_LOG_LEVEL_ERR);
    not_found_lines = 0;
    sent = tx_count;
    memset(q, 0, 12);
    q[0] = 0x11; q[1] = 100; q[8] = 2; q[9] = 125;
    n = mk_ip4(b, q, 12, 0, all_hosts);
    b[12] = 192; b[13] = 0; b[14] = 2; b[15] = 1;               /* 192.0.2.1 */
    fix_igmp_csum(b, n);
    feed_ip4(0, b, n);
    memset(q, 0, 28);
    q[0] = 130; q[4] = 0x27; q[5] = 0x10; q[24] = 2; q[25] = 125;
    n = mk_ip6(b, q, 28, 1, 0, 1);
    b[23] = 0x01;                                               /* fe80::1 */
    fix_mld_csum(b, n);
    feed_ip6(0, b, n);
    APP_LOG_SET_LEVEL(getenv("HARNESS_DEBUG") ? APP_LOG_LEVEL_DEBUG : APP_LOG_LEVEL_EMERG);
    fprintf(stderr, "  an IGMP and an MLD general query on Ethernet4: %zu frame(s) sent, "
            "%u \"Interface not found for phy_port\" line(s)\n", tx_count - sent, not_found_lines);
    bad |= tx_count - sent != 2 || not_found_lines;
    return bad;
}

/* The cli-long-* cases (sonic-l2mcd 0018): l2mcd_ctl's dumps build a line in
 * the 4000-byte pbuf with j += snprintf(pbuf + j, 4000 - j, ...). snprintf()
 * returns the length it would have written, so a line past 4000 bytes took j
 * past the end and the next size negative, as a size_t no bound: a write past
 * pbuf. kind 0: the VLAN's IGMP port list with 400 more entries (-c 5; about
 * 333 fill the line); kind 1: Ethernet8 a member of every VLAN (-c 6). The
 * dump must end with no line of 4000 characters or more. */
static int cli_long(int kind)
{
    UINT16 vir = (USHORT)vnode->ifindex;
    MCGRP_CLASS *igmp = IGMP_GET_INSTANCE_FROM_VRFINDEX(IPVRF_DEFAULT_VRF_IDX);
    l2mcd_if_tree_t *t1, *t2;
    char line[16384];
    size_t longest = 0, lines = 0, len;
    FILE *f = tmpfile();
    int i;

    if (!f)
        return 2;
    if (kind == 0) {
        for (i = 0; i < 400; i++)
            if (!mcgrp_add_phy_port(igmp, gIgmp.port_list[vir], 5000 + i))
                return 2;
    } else {
        t1 = l2mcd_kif_to_if(if_nametoindex("Ethernet8"));
        t2 = t1 ? l2mcd_if_to_kif(t1->ifid) : NULL;
        if (!t1 || !t2)
            return 2;
        for (i = 1; i < 4095; i++) {
            L2MCD_VLAN_BM_SET(t1->bm, i);
            L2MCD_VLAN_BM_SET(t2->bm, i);
        }
    }
    g_l2mcd_cmd_fp = f;
    if (kind == 0)
        l2mcd_dump_vdb_port_list(VID, 0);
    else
        l2mcd_dump_port_vlan_bm();
    g_l2mcd_cmd_fp = NULL;
    rewind(f);
    while (fgets(line, sizeof(line), f)) {
        lines++;
        len = strcspn(line, "\n");
        if (len > longest)
            longest = len;
    }
    fclose(f);
    fprintf(stderr, "  %s: %zu line(s) printed, the longest %zu characters (pbuf holds %d)\n",
            kind == 0 ? "the port list of a VLAN with 402 entries" : "the VLANs of a port in 4094 VLANs",
            lines, longest, 4000);
    return longest < 3000 || longest >= 4000 + 64;
}

static const char *only;
static int run(const char *name)
{
    if (only && strcmp(only, name))
        return 0;
    fprintf(stderr, "case %s\n", name);
    tx_count = tx_bytes = 0;
    return 1;
}

#define V4(name, claim)  do { size_t t = mk_ip4(pk, m, n, claim, v3_reports); save(name, pk, t); feed_ip4(1, pk, t); } while (0)
#define V4Q(name)        do { size_t t = mk_ip4(pk, m, n, 0, all_hosts); save(name, pk, t); feed_ip4(1, pk, t); } while (0)
#define V6(name, hbh, claim) do { size_t t = mk_ip6(pk, m, n, hbh, claim, 0x16); save(name, pk, t); feed_ip6(1, pk, t); } while (0)

int main(int argc, char **argv)
{
    static uint8_t m[4096], pk[4200];
    size_t n;

    only = argc > 1 ? argv[1] : NULL;
    if (only && !strncmp(only, "query-src-", 10))
        addr_order = strcmp(only, "query-src-addr-after") ? 1 : 2;
    if (only && !strncmp(only, "port-flap-vlan", 14)) {
        tag_port1 = 1;
        vid = atoi(only + 14);
    }
    if (setup() < 0)
        return 2;

    /* found on the DX010: queries left from 0.0.0.0 although l2mcd held the
     * VLAN's address (ve_portdb_tree under the VLAN id). Each order of the
     * address and snooping updates, and the live state (ve_ifindex the bare
     * VLAN id, l2mcd_ctl -c 3), must give the address as the source of the
     * group queries (ip_get_lowest_ip_address_on_port) and of a general
     * query. Only when named: the address is set up before the other cases. */
    if (only && (!strcmp(only, "query-src-addr-before") || !strcmp(only, "query-src-addr-after") ||
                 !strcmp(only, "query-src-bare-vid"))) {
        MCGRP_CLASS *igmp = IGMP_GET_INSTANCE_FROM_VRFINDEX(IPVRF_DEFAULT_VRF_IDX);
        UINT16 vir = (USHORT)vnode->ifindex;
        uint32_t lowest;

        run(only);
        if (!strcmp(only, "query-src-bare-vid"))
            vnode->ve_ifindex = VID;
        lowest = ip_get_lowest_ip_address_on_port(vir, MLD_VLAN);
        tx_igmp_src = 0; tx_igmp_type = -1;
        igmp_send_general_query(igmp, vir, PORT_INDEX_INVALID, 3, 0, 100);
        fprintf(stderr, "  Vlan%d ifindex 0x%x ve_ifindex 0x%x: lowest address 0x%08x, general query type 0x%x from 0x%08x (want 0x%08x)\n",
                VID, vnode->ifindex, vnode->ve_ifindex, lowest, tx_igmp_type, tx_igmp_src, VLAN_ADDR_U32);
        if (lowest != VLAN_ADDR_U32 || tx_igmp_type != 0x11 || tx_igmp_src != VLAN_ADDR_U32)
            abort();
        fprintf(stderr, "harness: all cases ran\n");
        return 0;
    }

    /* sanity: well-formed traffic still flows (and is forwarded to the router port) */
    if (run("igmp-valid")) {
        n = igmpv3_hdr(m, 2);
        n += igmpv3_rec(m + n, 1, 0, 1, 1, 0);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        V4("igmp-valid", 0);
        fprintf(stderr, "  forwarded %zu packet(s), %zu bytes\n", tx_count, tx_bytes);
    }
    if (run("igmp-valid-aux")) {    /* RFC 3376 aux data: one word, then a second record */
        n = igmpv3_hdr(m, 2);
        n += igmpv3_rec(m + n, 1, 1, 1, 1, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        V4("igmp-valid-aux", 0);
    }
    /* finding 1: the record walk trusts num_srcs, num_grps and aux_data_len */
    if (run("igmp-65535-sources")) {
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 1, 0, 65535, 1, 0);
        V4("igmp-65535-sources", 0);
    }
    if (run("igmp-65535-groups")) {
        n = igmpv3_hdr(m, 65535);
        n += igmpv3_rec(m + n, 1, 0, 0, 0, 0);
        V4("igmp-65535-groups", 0);
    }
    if (run("igmp-truncated-record")) {
        n = igmpv3_hdr(m, 2);
        n += igmpv3_rec(m + n, 1, 0, 1, 1, 0);
        m[n] = 1; m[n + 1] = 0; m[n + 2] = 0;
        n += 3;
        V4("igmp-truncated-record", 0);
    }
    if (run("igmp-aux-claimed")) {  /* 200 aux words claimed, none present */
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 1, 200, 0, 0, 0);
        V4("igmp-aux-claimed", 0);
    }
    /* finding 2: record types outside 1..6 index the stats and label arrays */
    if (run("igmp-type-0")) {
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 0, 0, 0, 0, 0);
        V4("igmp-type-0", 0);
    }
    if (run("igmp-type-200")) {
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 200, 0, 1, 1, 0);
        V4("igmp-type-200", 0);
    }
    /* finding 5: tot_len is trusted (and checksum 0 skips the check) */
    if (run("igmp-totlen-beyond-packet")) {
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 1, 0, 0, 0, 0);
        V4("igmp-totlen-beyond-packet", 1500);
    }
    if (run("igmp-totlen-forwarded")) { /* checksum 0, tot_len 300: forwarded as 300 bytes */
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        {
            size_t t = mk_ip4(pk, m, n, 300, v3_reports);
            pk[24 + 2] = pk[24 + 3] = 0;
            save("igmp-totlen-forwarded", pk, t);
            feed_ip4(1, pk, t);
        }
    }
    if (run("igmp-ihl-beyond-totlen")) {
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 1, 0, 0, 0, 0);
        {
            size_t t = mk_ip4(pk, m, n, 20, v3_reports);
            save("igmp-ihl-beyond-totlen", pk, t);
            feed_ip4(1, pk, t);
        }
    }
    if (run("igmp-short-message")) {    /* 4 bytes of IGMP: group read past the end */
        m[0] = 0x16; m[1] = 0; m[2] = 0; m[3] = 0;
        n = 4;
        V4("igmp-short-message", 0);
    }
    /* finding 6: query source lists are read with num_srcs in network order */
    if (run("igmp-v3-query-sources")) {
        memset(m, 0, 16);
        m[0] = 0x11; m[1] = 100;
        put16(m + 10, 1);
        m[12] = 192; m[14] = 2; m[15] = 30;
        n = 16;
        V4Q("igmp-v3-query-sources");
    }
    if (run("igmp-v1-query-group")) {  /* found by fuzzing the fixed tree: 8-byte v1 query, group set */
        memset(m, 0, 8);
        m[0] = 0x11; m[1] = 0;
        m[4] = 239; m[5] = 1; m[6] = 2; m[7] = 3;
        n = 8;
        V4Q("igmp-v1-query-group");
    }
    if (run("port-list-repeated")) { /* found on a VS: every port update opened another IGMP socket */
        int before = open_sockets(), after, i;
        l2mcd_if_tree_t *t = l2mcd_if_to_kif(port_idx[1]);
        fprintf(stderr, "  Ethernet8: if_tree %p igmp fd %d mld fd %d, /proc/net/packet %d\n", (void *)t,
                t ? t->igmp_sock_fd : -1, t ? t->mld_sock_fd : -1, packet_sockets_on("Ethernet8"));
        for (i = 0; i < 3; i++)
            cfg(L2MCD_SNOOP_PORT_LIST_MSG, L2MCD_IPV4_AFI, 0, 1, 2);
        after = open_sockets();
        t = l2mcd_if_to_kif(port_idx[1]);
        fprintf(stderr, "  Ethernet8: if_tree %p igmp fd %d mld fd %d\n", (void *)t, t ? t->igmp_sock_fd : -1, t ? t->mld_sock_fd : -1);
        fprintf(stderr, "  open sockets: %d, then %d after three more port lists\n", before, after);
        if (after != before)
            abort();
    }
    /* found on the DX010 (2026-11-15): after a breakout, a lane whose name
     * portdb no longer held (an earlier join had deleted the port) was numbered
     * 4096 + its kernel ifindex, which is the start index of Ethernet<ifindex>:
     * 4096 itself (Ethernet0, the uplink) for a lane reported before its netdev
     * existed, 4160 (Ethernet64) for one created as ifindex 64. l2mcd then
     * closed that port's sockets, dropped its tree, gave its index the lane's
     * name and deleted its group memberships under that name. Here Ethernet9
     * is reported before its netdev exists, and Ethernet10 is created as
     * ifindex 40, its link event first, as on the switch: 4096 + 40 is the index
     * of Ethernet40, a member of Vlan100 that has joined 239.1.2.3. Ethernet40
     * must keep its membership, its tree, its name and its sockets, and each
     * lane must get its own index. (This namespace's fallback tunnel devices
     * hold the low ifindexes, so the victim is not one of the VLAN's ports.) */
    if (run("port-list-breakout")) {
        const char *lane[2] = { "Ethernet9", "Ethernet10" };
        char spare[IF_NAMESIZE], linkname[L2MCD_IFNAME_SIZE];
        unsigned dels, v = L2MCD_PORTDB_PHYIF_START_IDX + 40;
        int k40, socks40, bad = 0, i;
        l2mcd_if_tree_t *t;
        char *nm;

        if (if_indextoname(40, spare)) {
            fprintf(stderr, "harness: setup failed: ifindex 40 is taken (%s)\n", spare);
            return 2;
        }
        /* Ethernet40: up, in Vlan100, a member of 239.1.2.3 */
        if (system("ip link add Ethernet40 type dummy && ip link set Ethernet40 up && ip link set Ethernet40 master Bridge"))
            return 2;
        k40 = if_nametoindex("Ethernet40");
        nl_drain();     /* its bridge port state */
        port_msg("Ethernet40", 1, 1);
        port_msg_type(L2MCD_VLAN_MEM_TABLE_UPDATE, "Ethernet40", 1, 1);
        port_idx[2] = portdb_get_portindex_from_ifname("Ethernet40");
        n = igmpv3_hdr(m, 1);
        n += igmpv3_rec(m + n, 4, 0, 0, 0, 0);
        {
            size_t tl = mk_ip4(pk, m, n, 0, v3_reports);
            feed_ip4(2, pk, tl);
        }
        socks40 = packet_sockets_on("Ethernet40");
        fprintf(stderr, "  Ethernet40: kif %d index %u, in Vlan100: %d, packet sockets %d\n", k40, port_idx[2],
                mld_is_port_member_of_vlan(vnode, port_idx[2]), socks40);
        if (port_idx[2] != v || !mld_is_port_member_of_vlan(vnode, v)) {
            fprintf(stderr, "harness: setup failed: Ethernet40 not set up\n");
            return 2;
        }
        dels = stub_l2mc_dels;
        /* an earlier join deleted both lanes: their netdevs, then their names */
        if (system("ip link add Ethernet9 type dummy && ip link add Ethernet10 type dummy"))
            return 2;
        port_msg("Ethernet9", 1, 0);
        port_msg("Ethernet10", 1, 0);
        if (system("ip link del Ethernet9 && ip link del Ethernet10"))
            return 2;
        port_msg("Ethernet9", 0, 0);
        port_msg("Ethernet10", 0, 0);
        /* the split: Ethernet9 before its netdev exists; Ethernet10 as ifindex 40 */
        port_msg("Ethernet9", 1, 0);
        if (system("ip link add Ethernet10 index 40 type dummy"))
            return 2;
        /* the link event's name, as l2mcd_nl_msg_handler() passes it: from a buffer, not a short string */
        snprintf(linkname, sizeof(linkname), "Ethernet10");
        l2mcd_portstate_update(40, 0, linkname);
        port_msg("Ethernet10", 1, 0);
        if (system("ip link add Ethernet9 type dummy"))
            return 2;
        snprintf(linkname, sizeof(linkname), "Ethernet9");
        l2mcd_portstate_update(if_nametoindex("Ethernet9"), 0, linkname);
        port_msg("Ethernet9", 1, 0);

        nm = portdb_get_ifname_from_portindex(L2MCD_PORTDB_PHYIF_START_IDX);
        fprintf(stderr, "  index %d is %s\n", L2MCD_PORTDB_PHYIF_START_IDX, nm ? nm : "(none)");
        bad |= !nm || strcmp(nm, "Ethernet0");
        nm = portdb_get_ifname_from_portindex(v);
        t = l2mcd_if_to_kif(v);
        fprintf(stderr, "  Ethernet40: index %u is %s, tree %s kif %d (want %d) igmp fd %d, packet sockets %d (were %d), in Vlan100: %d\n",
                v, nm ? nm : "(none)", t ? t->iname : "(none)", t ? (int)t->kif : -1, k40,
                t ? t->igmp_sock_fd : -1, packet_sockets_on("Ethernet40"), socks40, mld_is_port_member_of_vlan(vnode, v));
        bad |= !nm || strcmp(nm, "Ethernet40") || portdb_get_portindex_from_ifname("Ethernet40") != v;
        bad |= !t || strcmp(t->iname, "Ethernet40") || (int)t->kif != k40 || t->igmp_sock_fd <= 0 ||
               packet_sockets_on("Ethernet40") != socks40;
        fprintf(stderr, "  group members deleted: %u%s%s\n", stub_l2mc_dels - dels,
                stub_l2mc_dels != dels ? ", the last under " : "", stub_l2mc_dels != dels ? stub_l2mc_del_port : "");
        bad |= stub_l2mc_dels != dels;
        for (i = 0; i < 2; i++) {
            unsigned want = L2MCD_PORTDB_PHYIF_START_IDX + 9 + i, got = portdb_get_portindex_from_ifname((char *)lane[i]);
            int kif = if_nametoindex(lane[i]);
            t = l2mcd_kif_to_if(kif);
            fprintf(stderr, "  %s: index %u (want %u), tree at kif %d: %s index %d\n", lane[i], got, want, kif,
                    t ? t->iname : "(none)", t ? (int)t->ifid : -1);
            bad |= got != want || !t || strcmp(t->iname, lane[i]) || t->ifid != want;
        }
        if (bad)
            abort();
    }
    /* a port that is deleted from the port list: l2mcd_igmprx_sock_close() and
     * l2mcd_mldrx_sock_close() closed its two sockets, but
     * l2mcd_libevent_destroy() only event_del()ed their events, so both stayed
     * allocated (LeakSanitizer: 2 libevent events). Ethernet44 is created in the
     * case, so its events are not hidden with the setup's. */
    if (run("port-delete")) {
        if (system("ip link add Ethernet44 type dummy && ip link set Ethernet44 up"))
            return 2;
        port_msg("Ethernet44", 1, 1);
        fprintf(stderr, "  Ethernet44 added: index %u, packet sockets %d\n",
                portdb_get_portindex_from_ifname("Ethernet44"), packet_sockets_on("Ethernet44"));
        if (packet_sockets_on("Ethernet44") != 2) {
            fprintf(stderr, "harness: setup failed: Ethernet44 has no sockets\n");
            return 2;
        }
        port_msg("Ethernet44", 0, 0);
        fprintf(stderr, "  Ethernet44 deleted: index %u, packet sockets %d\n",
                portdb_get_portindex_from_ifname("Ethernet44"), packet_sockets_on("Ethernet44"));
    }
    /* a group member loses link or leaves the VLAN (member_stop above) */
    {
        static const struct { const char *name; int afi, leave; } mc[] = {
            { "member-link-down", L2MCD_IPV4_AFI, 0 },
            { "mld-member-link-down", L2MCD_IPV6_AFI, 0 },
            { "member-vlan-leave", L2MCD_IPV4_AFI, 1 },
        };
        unsigned i;
        int r;

        for (i = 0; i < sizeof(mc) / sizeof(mc[0]); i++) {
            /* each changes Ethernet8 for good: only when named (run.sh runs each in its own process) */
            if (!only || strcmp(only, mc[i].name))
                continue;
            run(mc[i].name);
            if ((r = member_stop(mc[i].afi, mc[i].leave)) == 2)
                return 2;
            if (r)
                abort();
        }
    }
    /* a port that is the last member of several groups stops (group_walk above) */
    {
        static const struct { const char *name; int afi, leave, kept; } gc[] = {
            { "groups-link-down", L2MCD_IPV4_AFI, 0, 3 },
            { "mld-groups-link-down", L2MCD_IPV6_AFI, 0, 3 },
            { "groups-vlan-leave", L2MCD_IPV4_AFI, 1, 3 },
            { "groups-link-down-all", L2MCD_IPV4_AFI, 0, 0 },
        };
        unsigned i;
        int r;

        for (i = 0; i < sizeof(gc) / sizeof(gc[0]); i++) {
            /* each changes Ethernet8 for good: only when named */
            if (!only || strcmp(only, gc[i].name))
                continue;
            run(gc[i].name);
            if ((r = group_walk(gc[i].afi, gc[i].leave, gc[i].kept)) == 2)
                return 2;
            if (r)
                abort();
        }
    }
    /* a port that is not forwarding (stp_case above); each changes Ethernet8: only when named */
    {
        static const struct { const char *name; int afi, kind; } st[] = {
            { "stp-rx", L2MCD_IPV4_AFI, 0 }, { "mld-stp-rx", L2MCD_IPV6_AFI, 0 },
            { "stp-tx", L2MCD_IPV4_AFI, 1 }, { "mld-stp-tx", L2MCD_IPV6_AFI, 1 },
            { "stp-leave", L2MCD_IPV4_AFI, 2 }, { "mld-stp-leave", L2MCD_IPV6_AFI, 2 },
            { "stp-static", L2MCD_IPV4_AFI, 3 }, { "mld-stp-static", L2MCD_IPV6_AFI, 3 },
            { "stp-unknown", L2MCD_IPV4_AFI, 4 }, { "stp-off", L2MCD_IPV4_AFI, 5 },
            { "mld-stp-off", L2MCD_IPV6_AFI, 5 },
        };
        unsigned i;
        int r;

        for (i = 0; i < sizeof(st) / sizeof(st[0]); i++) {
            if (!only || strcmp(only, st[i].name))
                continue;
            run(st[i].name);
            if ((r = stp_case(st[i].afi, st[i].kind)) == 2)
                return 2;
            if (r) {
                fprintf(stderr, "harness: IGMP/MLD crossed a port that is not forwarding\n");
                abort();
            }
        }
    }
    /* a static member beside another that loses link, or that also reports (static_age above) */
    {
        static const struct { const char *name; int afi, kind; } sc[] = {
            { "static-member-link-down", L2MCD_IPV4_AFI, 0 },
            { "mld-static-member-link-down", L2MCD_IPV6_AFI, 0 },
            { "static-member-reported", L2MCD_IPV4_AFI, 1 },
            { "mld-static-member-reported", L2MCD_IPV6_AFI, 1 },
        };
        unsigned i;
        int r;

        for (i = 0; i < sizeof(sc) / sizeof(sc[0]); i++) {
            /* each runs l2mcd's clock forward: only when named */
            if (!only || strcmp(only, sc[i].name))
                continue;
            run(sc[i].name);
            if ((r = static_age(sc[i].afi, sc[i].kind)) == 2)
                return 2;
            if (r) {
                fprintf(stderr, "harness: static member lost\n");
                abort();
            }
        }
    }
    /* a message on a port index portdb does not name (no_name above) */
    {
        static const char *nc[] = {
            "port-no-name-v2-report", "port-no-name-v3-report", "port-no-name-v2-leave",
            "mld-port-no-name-v1-report", "mld-port-no-name-v2-report", "mld-port-no-name-done",
        };
        unsigned i;
        int r;

        for (i = 0; i < sizeof(nc) / sizeof(nc[0]); i++) {
            /* each takes Ethernet8's name for good: only when named */
            if (!only || strcmp(only, nc[i]))
                continue;
            run(nc[i]);
            if ((r = no_name(i)) == 2)
                return 2;
            if (r)
                abort();
        }
    }
    /* a name or an index the port db already holds, added again (portdb_overlap above) */
    {
        static const char *pc[] = { "portdb-name-overwrite", "portdb-name-moved", "portdb-name-twice" };
        unsigned i;
        int r;

        for (i = 0; i < sizeof(pc) / sizeof(pc[0]); i++) {
            /* only when named: before the fix the first reads freed memory */
            if (!only || strcmp(only, pc[i]))
                continue;
            run(pc[i]);
            if ((r = portdb_overlap(i)) == 2)
                return 2;
            if (r)
                abort();
        }
    }
    /* a member port's link flaps, in a VLAN numbered above 2048 and in one below (port_flap above) */
    if (only && (!strcmp(only, "port-flap-vlan4094") || !strcmp(only, "port-flap-vlan100"))) {
        run(only);
        if (port_flap()) {
            fprintf(stderr, "harness: dead port entries\n");
            abort();
        }
    }
    /* a dump line longer than l2mcd_cli.c's buffer (cli_long above); only when named: each changes the setup */
    if (only && (!strcmp(only, "cli-long-port-list") || !strcmp(only, "cli-long-vlan-bitmap"))) {
        int r;

        run(only);
        if ((r = cli_long(strcmp(only, "cli-long-port-list") != 0)) == 2)
            return 2;
        if (r) {
            fprintf(stderr, "harness: dump line not held to the buffer\n");
            abort();
        }
    }
    if (run("mld-valid")) {
        n = mldv2_hdr(m, 3);
        n += mldv2_rec(m + n, 1, 0, 1, 1, 0);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        n += mldv2_rec(m + n, 1, 0, 2, 2, 0);
        V6("mld-valid", 1, 0);
        fprintf(stderr, "  forwarded %zu packet(s), %zu bytes\n", tx_count, tx_bytes);
    }
    /* finding 3: the MLDv2 walk (cumulative offset, aux ignored, no bounds) */
    if (run("mld-65535-sources")) {
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 1, 0, 65535, 1, 0);
        V6("mld-65535-sources", 1, 0);
    }
    if (run("mld-65535-groups")) {
        n = mldv2_hdr(m, 65535);
        n += mldv2_rec(m + n, 1, 0, 0, 0, 0);
        V6("mld-65535-groups", 1, 0);
    }
    if (run("mld-zero-sources-with-aux")) {
        n = mldv2_hdr(m, 2);
        n += mldv2_rec(m + n, 4, 2, 0, 0, 2);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        V6("mld-zero-sources-with-aux", 1, 0);
    }
    if (run("mld-type-0")) {
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 0, 0, 0, 0, 0);
        V6("mld-type-0", 1, 0);
    }
    if (run("mld-type-200")) {
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 200, 0, 1, 1, 0);
        V6("mld-type-200", 1, 0);
    }
    /* finding 4: receive_mld_packet trusts the header chain and drops nothing */
    if (run("mld-no-hbh")) {        /* next header ICMPv6: hbh_len never set */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        V6("mld-no-hbh", 0, 0);
    }
    if (run("mld-hbh-oversized")) { /* hop-by-hop claims 2048 bytes */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        {
            size_t t = mk_ip6(pk, m, n, 1, 0, 0x16);
            pk[41] = 255;
            save("mld-hbh-oversized", pk, t);
            feed_ip6(1, pk, t);
        }
    }
    if (run("mld-payload-beyond-packet")) {  /* a nonzero checksum, so it is computed */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 4, 0, 0, 0, 0);
        {
            size_t t = mk_ip6(pk, m, n, 1, 1400, 0x16);
            pk[48 + 2] = 0x12; pk[48 + 3] = 0x34;
            save("mld-payload-beyond-packet", pk, t);
            feed_ip6(1, pk, t);
        }
    }
    if (run("mld-v2-query-sources")) {  /* finding 6 for MLD: needs a membership first */
        n = mldv2_hdr(m, 1);
        n += mldv2_rec(m + n, 1, 0, 1, 1, 0);
        V6("mld-v2-query-sources-join", 1, 0);
        memset(m, 0, 44);
        m[0] = 130; m[4] = 0x03; m[5] = 0xe8;
        m[8] = 0xff; m[9] = 0x3e; m[23] = 0x01;                 /* ff3e::1 */
        put16(m + 26, 1);
        m[28] = 0x20; m[29] = 0x01; m[30] = 0x0d; m[31] = 0xb8; m[43] = 1;
        n = 44;
        {
            size_t t = mk_ip6(pk, m, n, 1, 0, 0);
            pk[24] = 0xff; pk[25] = 0x3e; pk[39] = 0x01;        /* to ff3e::1 */
            fix_mld_csum(pk, t);
            save("mld-v2-query-sources", pk, t);
            feed_ip6(1, pk, t);
        }
    }
#ifdef L2MCD_RX_DROP_COUNTERS
    fprintf(stderr, "harness: dropped as malformed: igmp %u, mld %u; forwarded %zu packet(s)\n",
            g_rx_stats_malformed_igmp, g_rx_stats_malformed_mld, tx_count);
#endif
    fprintf(stderr, "harness: all cases ran\n");
    return 0;
}
#endif
