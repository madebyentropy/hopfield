import { withTnl } from "@madebyentropy/tnl/next";

export default withTnl({
  async headers() {
    return [
      {
        source: "/:path*",
        headers: [{ key: "X-Tnl-Fixture", value: "next" }],
      },
    ];
  },
});
