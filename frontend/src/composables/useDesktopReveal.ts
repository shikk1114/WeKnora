// [desktop-reveal] 二开 FG-1：把"本地目录文档"从行菜单直接带回磁盘原文。
//
// 本地目录（local_folder）文档按引用入库，原文件始终留在用户自己的目录里，
// knowledge.metadata 登记 local_folder_root（数据源根目录）+ local_path（相对路径）。
// 桌面版通过 Wails 绑定 RevealLocalFolderSource / OpenLocalFolderSource 打开，
// 浏览器版没有绑定，调用方据此隐藏入口（函数返回 false，不做任何动作）。
//
// 安全性由后端负责：后端只拼"根目录 + 相对路径"，禁止 ".."、绝对路径与符号链接逃逸，
// 并用库内已登记的 local_folder 数据源根目录做白名单核对；"打开源文件"还限制扩展名白名单。
import { MessagePlugin } from 'tdesign-vue-next';
import { useI18n } from 'vue-i18n';

type LocalFolderKnowledge = {
  metadata?: Record<string, any> | null;
};

type DesktopAppBridge = {
  RevealLocalFolderSource?: (root: string, rel: string) => Promise<string>;
  OpenLocalFolderSource?: (root: string, rel: string) => Promise<string>;
};

function desktopApp(): DesktopAppBridge | undefined {
  return (window as unknown as { go?: { main?: { App?: DesktopAppBridge } } })?.go?.main?.App;
}

function errorText(err: unknown): string {
  if (typeof err === 'string') return err;
  if (err instanceof Error) return err.message;
  return String(err ?? '');
}

export function useDesktopReveal() {
  const { t } = useI18n();

  /** 桌面版是否具备"跳回磁盘原文"的能力（决定菜单是否出现）。 */
  const desktopRevealAvailable = (): boolean => {
    const app = desktopApp();
    return (
      typeof app?.RevealLocalFolderSource === 'function' &&
      typeof app?.OpenLocalFolderSource === 'function'
    );
  };

  const readRef = (item: LocalFolderKnowledge) => {
    const meta = (item?.metadata ?? {}) as Record<string, any>;
    const root = typeof meta.local_folder_root === 'string' ? meta.local_folder_root : '';
    const rel = typeof meta.local_path === 'string' ? meta.local_path : '';
    return { root: root.trim(), rel: rel.trim() };
  };

  async function call(
    item: LocalFolderKnowledge,
    fn?: (root: string, rel: string) => Promise<string>,
    failKey: 'revealActionFailed' | 'openSourceActionFailed' = 'revealActionFailed',
  ): Promise<boolean> {
    if (!fn) return false;
    const { root, rel } = readRef(item);
    if (!root || !rel) {
      MessagePlugin.warning(t(`knowledgeBase.${failKey}`, { reason: t('knowledgeBase.localPathMissing') }));
      return false;
    }
    try {
      await fn(root, rel);
      return true;
    } catch (err) {
      MessagePlugin.error(t(`knowledgeBase.${failKey}`, { reason: errorText(err) }));
      return false;
    }
  }

  /** 在系统文件管理器中选中并定位源文件。 */
  const revealInFolder = (item: LocalFolderKnowledge) =>
    call(item, desktopApp()?.RevealLocalFolderSource, 'revealActionFailed');

  /** 用系统默认程序打开源文件（后端限制扩展名白名单）。 */
  const openSourceFile = (item: LocalFolderKnowledge) =>
    call(item, desktopApp()?.OpenLocalFolderSource, 'openSourceActionFailed');

  return { desktopRevealAvailable, revealInFolder, openSourceFile };
}
