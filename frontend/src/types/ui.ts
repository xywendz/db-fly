export interface MenuItem {
  label?: string;
  icon?: string;
  danger?: boolean;
  disabled?: boolean;
  separator?: boolean;
  /** 子菜单项：非空时该项悬停展开二级菜单，点击自身不触发 action。 */
  children?: MenuItem[];
  action?: () => void;
}
