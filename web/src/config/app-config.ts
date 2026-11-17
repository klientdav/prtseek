import packageJson from "../../package.json";

const currentYear = new Date().getFullYear();

export const APP_CONFIG = {
  name: "Witch Chef",
  version: packageJson.version,
  copyright: `© ${currentYear}, Witch Chef.`,
  meta: {
    title: "Witch Chef — 研究终端",
    description: "Witch Chef · 分析、研究与验证工作台",
  },
};
